// Package controlapi exposes the always-on control and status HTTP API used by
// the VLX_ChatBridge web GUI. It runs independently of the Server module so the
// GUI can reach the backend even when that module is disabled.
package controlapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/events"
	"VLX_ChatBridge/internal/core/module"
	"VLX_ChatBridge/internal/modules/chatflow/audio"
	"VLX_ChatBridge/internal/modules/chatflow/twitch"

	"go.uber.org/zap"
)

// toggle describes one persistable boolean flag exposed to the GUI.
type toggle struct {
	Key   string
	Label string
	Path  []string
}

// moduleToggles are the top-level modules (matching Module.Name()).
var moduleToggles = []toggle{
	{"Server", "Server", []string{"modules", "server_enabled"}},
	{"ChatFlow", "ChatFlow", []string{"modules", "chatflow_enabled"}},
	{"AudioBridge", "AudioBridge", []string{"modules", "audiobridge_enabled"}},
	{"Streaming", "Streaming", []string{"modules", "streaming_enabled"}},
	{"AudioSource", "AudioSource", []string{"modules", "audio_source_enabled"}},
	{"Connector", "Connector", []string{"modules", "connector_enabled"}},
}

// featureToggles are the submodule-level boolean flags.
var featureToggles = []toggle{
	{"overlay.enable", "Overlay (master)", []string{"overlay", "enable"}},
	{"overlay.emotes.html", "Emotes \u2192 HTML", []string{"overlay", "emotes", "html"}},
	{"overlay.alerts.html", "Alerts \u2192 HTML", []string{"overlay", "alerts", "html"}},
	{"overlay.alerts.discord", "Alerts \u2192 Discord", []string{"overlay", "alerts", "discord"}},
	{"overlay.alerts.streaming", "Alerts \u2192 Streaming", []string{"overlay", "alerts", "streaming"}},
	{"overlay.chat.html", "Chat \u2192 HTML", []string{"overlay", "chat", "html"}},
	{"overlay.chat.discord", "Chat \u2192 Discord", []string{"overlay", "chat", "discord"}},
	{"overlay.chat.streaming", "Chat \u2192 Streaming", []string{"overlay", "chat", "streaming"}},
	{"overlay.scenes.enable", "Scenes (enable)", []string{"overlay", "scenes", "enable"}},
	{"overlay.scenes.html", "Scenes \u2192 HTML", []string{"overlay", "scenes", "html"}},
	{"overlay.scenes.discord", "Scenes \u2192 Discord", []string{"overlay", "scenes", "discord"}},
	{"overlay.scenes.streaming", "Scenes \u2192 Streaming", []string{"overlay", "scenes", "streaming"}},
	{"overlay.gps.html", "GPS \u2192 HTML", []string{"overlay", "gps", "html"}},
	{"audio_source.enable", "Audio Source (enable)", []string{"audio_source", "enable"}},
	{"audio_source.discord", "Audio Source \u2192 Discord", []string{"audio_source", "discord"}},
	{"audio_source.streaming", "Audio Source \u2192 Streaming", []string{"audio_source", "streaming"}},
	{"discord.streaming", "Discord capture \u2192 Streaming", []string{"discord", "streaming"}},
	{"streaming.enable", "Streaming (enable)", []string{"streaming", "enable"}},
	{"connector.ipc_control_out", "Connector IPC Out", []string{"connector", "ipc_control_out"}},
	{"announce.enable", "Announce (enable)", []string{"announce", "enable"}},
	{"announce.end_enable", "Announce end message", []string{"announce", "end_enable"}},
	{"announce.embed_enable", "Announce embed", []string{"announce", "embed_enable"}},
	{"announce.twitch.enable", "Announce \u2192 Twitch", []string{"announce", "twitch", "enable"}},
	{"announce.youtube.enable", "Announce \u2192 YouTube", []string{"announce", "youtube", "enable"}},
}

// volumeKeys maps volume slider keys to their YAML paths.
var volumeKeys = map[string][]string{
	"overlay.alerts.volume": {"overlay", "alerts", "volume"},
	"overlay.chat.volume":   {"overlay", "chat", "volume"},
	"overlay.scenes.volume": {"overlay", "scenes", "volume"},
	"streaming.volume":      {"streaming", "volume"},
}

// liveToggleModules are modules whose Start/Stop are safe to cycle in-process,
// so the control API applies their toggles live (no restart needed).
var liveToggleModules = map[string]bool{
	"Server":      true,
	"ChatFlow":    true,
	"AudioBridge": true,
	"Streaming":   true,
	"AudioSource": true,
	"Connector":   true,
}

func lookup(list []toggle, key string) (toggle, bool) {
	for _, t := range list {
		if t.Key == key {
			return t, true
		}
	}
	return toggle{}, false
}

// Server is the control/status HTTP API.
type Server struct {
	cfgPath  string
	user     string
	pass     string
	manager  *module.Manager
	shutdown func()
	httpSrv  *http.Server
	liveCfg  *config.Config

	mu    sync.Mutex
	dirty bool // a persisted change is awaiting a restart
}

// SetLiveConfig attaches the shared in-memory *config.Config so feature toggles
// and volume adjustments take effect immediately without requiring a process restart.
func (s *Server) SetLiveConfig(cfg *config.Config) {
	s.mu.Lock()
	s.liveCfg = cfg
	s.mu.Unlock()
}

// New builds the control API server. If user is empty, requests are not
// authenticated (the 127.0.0.1 bind is then the only trust boundary).
func New(cfgPath, bindAddr, port, user, pass string, mgr *module.Manager, shutdown func()) *Server {
	s := &Server{
		cfgPath:  cfgPath,
		user:     user,
		pass:     pass,
		manager:  mgr,
		shutdown: shutdown,
	}

	if bindAddr == "" {
		bindAddr = "127.0.0.1"
	}
	if port == "" {
		port = "8760"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/api/status", s.auth(s.handleStatus))
	mux.HandleFunc("/api/module", s.auth(s.handleModuleToggle))
	mux.HandleFunc("/api/feature", s.auth(s.handleFeatureToggle))
	mux.HandleFunc("/api/volume", s.auth(s.handleVolumeSet))
	mux.HandleFunc("/api/alert", s.auth(s.handleAlert))
	mux.HandleFunc("/api/commands", s.auth(s.handleCommandsList))
	mux.HandleFunc("/api/commands/run", s.auth(s.handleCommandRun))
	mux.HandleFunc("/api/commands/reload", s.auth(s.handleCommandsReload))
	mux.HandleFunc("/api/shutdown", s.auth(s.handleShutdown))

	s.httpSrv = &http.Server{
		Addr:    bindAddr + ":" + port,
		Handler: mux,
	}
	return s
}

// Start runs the HTTP server in the background.
func (s *Server) Start() {
	go func() {
		log.Printf("[ControlAPI] listening on %s", s.httpSrv.Addr)
		if err := s.httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[ControlAPI] server error: %v", err)
		}
	}()
}

// Stop gracefully shuts the HTTP server down.
func (s *Server) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.httpSrv.Shutdown(ctx)
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.user != "" {
			u, p, ok := r.BasicAuth()
			if !ok ||
				subtle.ConstantTimeCompare([]byte(u), []byte(s.user)) != 1 ||
				subtle.ConstantTimeCompare([]byte(p), []byte(s.pass)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="VLX_ChatBridge"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type moduleStatus struct {
	Name              string `json:"name"`
	Path              string `json:"path"`
	EnabledInSettings bool   `json:"enabled_in_settings"`
	Running           bool   `json:"running"`
	Toggleable        bool   `json:"toggleable"`
}

type featureStatus struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	State      bool   `json:"state"`
	Toggleable bool   `json:"toggleable"`
}

type statusResponse struct {
	Modules        []moduleStatus  `json:"modules"`
	Features       []featureStatus `json:"features"`
	Volumes        map[string]int  `json:"volumes"`
	RestartPending bool            `json:"restart_pending"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	// Build the set of paths to read in a single file pass.
	paths := make(map[string][]string, len(moduleToggles)+len(featureToggles))
	for _, t := range moduleToggles {
		paths[t.Key] = t.Path
	}
	for _, t := range featureToggles {
		paths[t.Key] = t.Path
	}

	flags, err := config.LoadFlags(s.cfgPath, paths)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	vols, _ := config.LoadInts(s.cfgPath, volumeKeys)
	if vols == nil {
		vols = make(map[string]int)
	}

	running := make(map[string]bool)
	for _, st := range s.manager.Statuses() {
		running[st.Name] = st.Running
	}

	resp := statusResponse{
		Volumes: vols,
	}
	divergent := false
	for _, t := range moduleToggles {
		en := flags[t.Key]
		run := running[t.Key]
		if en != run {
			divergent = true
		}
		resp.Modules = append(resp.Modules, moduleStatus{
			Name:              t.Key,
			Path:              strings.Join(t.Path, "."),
			EnabledInSettings: en,
			Running:           run,
			Toggleable:        true,
		})
	}
	for _, t := range featureToggles {
		resp.Features = append(resp.Features, featureStatus{
			Key:        t.Key,
			Label:      t.Label,
			State:      flags[t.Key],
			Toggleable: true,
		})
	}

	s.mu.Lock()
	resp.RestartPending = s.dirty || divergent
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, resp)
}

type moduleToggleReq struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

func (s *Server) handleModuleToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var req moduleToggleReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if _, ok := lookup(moduleToggles, req.Name); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown module"})
		return
	}
	if err := config.SetModuleEnabled(s.cfgPath, req.Name, req.Enabled); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	if liveToggleModules[req.Name] {
		var applyErr error
		if req.Enabled {
			if !s.manager.IsRunning(req.Name) {
				applyErr = s.manager.StartModule(req.Name)
			}
		} else {
			if s.manager.IsRunning(req.Name) {
				applyErr = s.manager.StopModule(req.Name)
			}
		}
		if applyErr != nil {
			writeJSON(w, http.StatusInternalServerError,
				map[string]interface{}{"error": applyErr.Error(), "persisted": true})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "restart_required": false})
		return
	}

	s.markDirty()
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "restart_required": true})
}

type featureToggleReq struct {
	Key     string `json:"key"`
	Enabled bool   `json:"enabled"`
}

func (s *Server) handleFeatureToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var req featureToggleReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	t, ok := lookup(featureToggles, req.Key)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown feature"})
		return
	}
	if err := config.SetBoolByPath(s.cfgPath, t.Path, req.Enabled); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	s.mu.Lock()
	cfg := s.liveCfg
	s.mu.Unlock()

	if cfg != nil {
		moduleToCycle := applyFeatureToLiveConfig(cfg, req.Key, req.Enabled)
		if moduleToCycle != "" && s.manager != nil && s.manager.IsRunning(moduleToCycle) {
			_ = s.manager.StopModule(moduleToCycle)
			if err := s.manager.StartModule(moduleToCycle); err != nil {
				writeJSON(w, http.StatusInternalServerError,
					map[string]interface{}{"error": err.Error(), "persisted": true})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "restart_required": false})
		return
	}

	s.markDirty()
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "restart_required": true})
}

// applyFeatureToLiveConfig updates the in-memory Config struct and returns the
// module name to cycle if the flag is only inspected at module Start().
func applyFeatureToLiveConfig(cfg *config.Config, key string, val bool) string {
	b := config.YesNoBool(val)
	switch key {
	case "overlay.enable":
		cfg.Overlay.Enable = b
	case "overlay.emotes.html":
		cfg.Overlay.Emotes.HTML = b
	case "overlay.alerts.html":
		cfg.Overlay.Alerts.HTML = b
	case "overlay.alerts.discord":
		cfg.Overlay.Alerts.Discord = b
	case "overlay.alerts.streaming":
		cfg.Overlay.Alerts.Streaming = b
	case "overlay.chat.html":
		cfg.Overlay.Chat.HTML = b
	case "overlay.chat.discord":
		cfg.Overlay.Chat.Discord = b
	case "overlay.chat.streaming":
		cfg.Overlay.Chat.Streaming = b
	case "overlay.scenes.enable":
		cfg.Overlay.Scenes.Enable = b
	case "overlay.scenes.html":
		cfg.Overlay.Scenes.HTML = b
	case "overlay.scenes.discord":
		cfg.Overlay.Scenes.Discord = b
	case "overlay.scenes.streaming":
		cfg.Overlay.Scenes.Streaming = b
	case "overlay.gps.html":
		cfg.Overlay.GPS.HTML = b
	case "audio_source.enable":
		cfg.AudioSource.Enable = b
		return "AudioSource"
	case "audio_source.discord":
		cfg.AudioSource.Discord = b
	case "audio_source.streaming":
		cfg.AudioSource.Streaming = b
	case "discord.streaming":
		cfg.Discord.Streaming = b
		return "AudioBridge"
	case "streaming.enable":
		cfg.Streaming.Enable = b
		return "Streaming"
	case "connector.ipc_control_out":
		cfg.Connector.IPCControlOut = b
		return "Connector"
	case "announce.enable":
		cfg.Announce.Enable = b
		return "ChatFlow"
	case "announce.end_enable":
		cfg.Announce.EndEnable = b
		return "ChatFlow"
	case "announce.embed_enable":
		cfg.Announce.EmbedEnable = b
		return "ChatFlow"
	case "announce.twitch.enable":
		cfg.Announce.Twitch.Enable = b
		return "ChatFlow"
	case "announce.youtube.enable":
		cfg.Announce.YouTube.Enable = b
		return "ChatFlow"
	}
	return ""
}

type volumeSetReq struct {
	Key   string `json:"key"`
	Value int    `json:"value"`
}

type volumeSetter interface {
	SetVolume(v int)
}

func (s *Server) handleVolumeSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var req volumeSetReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	path, ok := volumeKeys[req.Key]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown volume key"})
		return
	}
	if req.Value < 0 {
		req.Value = 0
	} else if req.Value > 100 {
		req.Value = 100
	}
	if err := config.SetIntByPath(s.cfgPath, path, req.Value); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	s.mu.Lock()
	cfg := s.liveCfg
	s.mu.Unlock()

	if cfg != nil {
		switch req.Key {
		case "overlay.alerts.volume":
			cfg.Overlay.Alerts.Volume = req.Value
		case "overlay.chat.volume":
			cfg.Overlay.Chat.Volume = req.Value
		case "overlay.scenes.volume":
			cfg.Overlay.Scenes.Volume = req.Value
		case "streaming.volume":
			cfg.Streaming.Volume = req.Value
			if s.manager != nil {
				if mod := s.manager.GetModule("Streaming"); mod != nil {
					if vs, ok := mod.(volumeSetter); ok {
						vs.SetVolume(req.Value)
					}
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "value": req.Value, "restart_required": false})
}

type chatFlowControllable interface {
	TriggerTestAlert()
	ReloadCommands() (int, error)
	BroadcastOverlay(payload interface{})
}

func (s *Server) handleAlert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if s.manager != nil {
		if mod := s.manager.GetModule("ChatFlow"); mod != nil {
			if cf, ok := mod.(chatFlowControllable); ok {
				cf.TriggerTestAlert()
				writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "message": "Test alert triggered"})
				return
			}
		}
	}

	// Fallback if ChatFlow module is not registered
	s.mu.Lock()
	cfg := s.liveCfg
	s.mu.Unlock()
	if cfg != nil {
		go func() {
			baseDir := cfg.ChatBridgeDIR
			if baseDir == "" {
				baseDir = "."
			}
			fullPath := filepath.Join(baseDir, "static", "alerts", "alert.mp3")
			_ = audio.DecodeMediaToPCM("test_alert", fullPath, bool(cfg.Overlay.Alerts.Streaming), bool(cfg.Overlay.Alerts.Discord), cfg.Overlay.Alerts.Volume)
		}()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "message": "Test alert triggered"})
}

type commandItem struct {
	Name              string `json:"name"`
	Permission        string `json:"permission"`
	MediaType         string `json:"media_type"`
	IsBroadcasterOnly bool   `json:"is_broadcaster_only"`
	Description       string `json:"description"`
	Filename          string `json:"filename"`
	ActionCount       int    `json:"action_count"`
}

func (s *Server) resolveBaseDir() string {
	s.mu.Lock()
	cfg := s.liveCfg
	s.mu.Unlock()
	if cfg != nil && cfg.ChatBridgeDIR != "" {
		return cfg.ChatBridgeDIR
	}
	if s.cfgPath != "" {
		return filepath.Dir(filepath.Dir(s.cfgPath))
	}
	return "."
}

func (s *Server) handleCommandsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	chatStaticDir := filepath.Join(s.resolveBaseDir(), "static", "chat")
	logger := zap.NewNop()
	cmdMap, err := twitch.ScanAudioCommands(chatStaticDir, logger)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	items := make([]commandItem, 0, len(cmdMap))
	for name, cmd := range cmdMap {
		items = append(items, commandItem{
			Name:              name,
			Permission:        cmd.Permission,
			MediaType:         cmd.MediaType,
			IsBroadcasterOnly: cmd.IsBroadcasterOnly,
			Description:       cmd.Description,
			Filename:          cmd.Filename,
			ActionCount:       len(cmd.Actions),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Permission != items[j].Permission {
			return items[i].Permission < items[j].Permission
		}
		return items[i].Name < items[j].Name
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{"commands": items})
}

func (s *Server) handleCommandsReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if s.manager != nil {
		if mod := s.manager.GetModule("ChatFlow"); mod != nil {
			if cf, ok := mod.(chatFlowControllable); ok {
				count, err := cf.ReloadCommands()
				if err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
				writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "count": count})
				return
			}
		}
	}
	chatStaticDir := filepath.Join(s.resolveBaseDir(), "static", "chat")
	cmdMap, err := twitch.ScanAudioCommands(chatStaticDir, zap.NewNop())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "count": len(cmdMap)})
}

type commandRunReq struct {
	Name string `json:"name"`
}

func (s *Server) handleCommandRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	var req commandRunReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	commandName := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(req.Name), "!"))
	if commandName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "command name is required"})
		return
	}

	baseDir := s.resolveBaseDir()
	chatStaticDir := filepath.Join(baseDir, "static", "chat")
	cmdMap, err := twitch.ScanAudioCommands(chatStaticDir, zap.NewNop())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	cmdData, exists := cmdMap[commandName]
	if !exists {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown command"})
		return
	}

	var cf chatFlowControllable
	if s.manager != nil {
		if mod := s.manager.GetModule("ChatFlow"); mod != nil {
			cf, _ = mod.(chatFlowControllable)
		}
	}

	if cmdData.MediaType == "multi_action" {
		for _, action := range cmdData.Actions {
			transport, _ := action["transport"].(string)
			if transport == "ipc" {
				action["is_broadcaster"] = true
				action["command"] = "!" + commandName
				action["type"] = "ipc_control"
				if cf != nil {
					cf.BroadcastOverlay(action)
				}
				if outData, err := json.Marshal(action); err == nil {
					select {
					case events.ControlBroadcastChan <- outData:
					default:
					}
				}
			} else if transport == "webhook" {
				go func(reqData twitch.ActionPayload) {
					method, _ := reqData["method"].(string)
					url, _ := reqData["url"].(string)
					if method == "" || url == "" {
						return
					}
					var reqBody io.Reader
					if bodyData, ok := reqData["payload"]; ok {
						jsonBody, _ := json.Marshal(bodyData)
						reqBody = bytes.NewBuffer(jsonBody)
					}
					httpReq, err := http.NewRequest(method, url, reqBody)
					if err != nil {
						return
					}
					if headers, ok := reqData["headers"].(map[string]interface{}); ok {
						for k, v := range headers {
							if valStr, isStr := v.(string); isStr {
								httpReq.Header.Set(k, valStr)
							}
						}
					}
					httpReq.Header.Set("Content-Type", "application/json")
					resp, err := twitch.DoWebhookRequest(httpReq)
					if err == nil && resp != nil {
						_ = resp.Body.Close()
					}
				}(action)
			}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "command": commandName, "media_type": cmdData.MediaType})
		return
	}

	payload := twitch.ChatAlertPayload{
		Type:           "sound_command",
		Filename:       cmdData.Filename,
		MediaType:      cmdData.MediaType,
		Command:        "!" + commandName,
		IsBroadcaster:  true,
		IsOwnerCommand: cmdData.IsBroadcasterOnly,
	}

	s.mu.Lock()
	cfg := s.liveCfg
	s.mu.Unlock()

	htmlEnabled := true
	streamingEnabled := false
	discordEnabled := false
	vol := 100
	if cfg != nil {
		htmlEnabled = bool(cfg.Overlay.Enable) && bool(cfg.Overlay.Chat.HTML)
		streamingEnabled = bool(cfg.Overlay.Enable) && bool(cfg.Overlay.Chat.Streaming)
		discordEnabled = bool(cfg.Overlay.Enable) && bool(cfg.Overlay.Chat.Discord)
		vol = cfg.Overlay.Chat.Volume
	}
	if htmlEnabled && cf != nil {
		cf.BroadcastOverlay(payload)
	}
	if streamingEnabled || discordEnabled {
		fullPath := filepath.Join(chatStaticDir, cmdData.Filename)
		go audio.PlayAlert("chat_command_"+commandName, fullPath, streamingEnabled, discordEnabled, vol)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "command": commandName, "media_type": cmdData.MediaType})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	go func() {
		time.Sleep(150 * time.Millisecond)
		if s.shutdown != nil {
			s.shutdown()
		}
	}()
}

func (s *Server) markDirty() {
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
