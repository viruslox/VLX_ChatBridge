package chatflow

import (
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/module"
	"VLX_ChatBridge/internal/modules/chatflow/announcer"
	"VLX_ChatBridge/internal/modules/chatflow/audio"
	"VLX_ChatBridge/internal/modules/chatflow/database"
	"VLX_ChatBridge/internal/modules/chatflow/twitch"
	"VLX_ChatBridge/internal/modules/chatflow/websocket"
	"VLX_ChatBridge/internal/modules/chatflow/youtube"

	"go.uber.org/zap"

	_ "github.com/mattn/go-sqlite3"
)

// Module represents the ChatFlow component.
type Module struct {
	config     *config.Config
	controller module.Controller
	mux        *http.ServeMux

	regOnce       sync.Once    // routes are registered on the shared mux exactly once
	mu            sync.RWMutex // guards the fields below (rebuilt across Start/Stop)
	started       bool
	logger        *zap.Logger
	hub           *websocket.Hub
	twitchClient  *twitch.Client
	chatClient    *twitch.ChatClient
	youtubeClient *youtube.Client
	db            *database.DB
}

// NewModule creates a new instance of the ChatFlow module.
func NewModule(cfg *config.Config, ctrl module.Controller, mux *http.ServeMux) *Module {
	return &Module{
		config:     cfg,
		controller: ctrl,
		mux:        mux,
	}
}

// state returns a consistent snapshot of the runtime fields. Handlers use this
// so a request that arrives while the module is stopped (or mid-restart) sees a
// coherent view and can respond 503 instead of dereferencing a nil/rebuilt ref.
func (m *Module) state() (bool, *websocket.Hub, *zap.Logger, *twitch.Client) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.started, m.hub, m.logger, m.twitchClient
}

// Start initializes and starts the ChatFlow components.
func (m *Module) Start() error {
	log.Println("[ChatFlow] Starting module...")

	// Register routes exactly once. On a second Start (runtime re-enable) this
	// block is skipped, so the shared mux is never re-registered (which panics).
	// The handlers gate on state(), so they are safe before the first Start
	// finishes publishing resources and after a Stop tears them down.
	m.regOnce.Do(func() {
		wsPath := m.config.Server.WebsocketPath
		if wsPath == "" {
			wsPath = "/ws"
		}
		if !strings.HasPrefix(wsPath, "/") {
			wsPath = "/" + wsPath
		}
		m.mux.HandleFunc(wsPath, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != wsPath {
				http.Error(w, "Not found", http.StatusNotFound)
				return
			}
			started, hub, logger, _ := m.state()
			if !started || hub == nil {
				http.Error(w, "ChatFlow not running", http.StatusServiceUnavailable)
				return
			}
			allowedOrigins := m.config.Server.AllowedOrigins
			if len(allowedOrigins) == 0 {
				allowedOrigins = []string{"*"}
			}
			websocket.ServeWs(hub, logger, allowedOrigins, w, r)
		})

		m.mux.HandleFunc("/webhooks/twitch", func(w http.ResponseWriter, r *http.Request) {
			started, _, _, tc := m.state()
			if !started || tc == nil {
				http.Error(w, "ChatFlow not running", http.StatusServiceUnavailable)
				return
			}
			tc.HandleEventSubCallback(w, r)
		})

		m.mux.HandleFunc("/static/alerts_overlay.html", func(w http.ResponseWriter, r *http.Request) {
			m.serveTemplate(w, r, "alerts_overlay.html")
		})
		m.mux.HandleFunc("/static/chat_overlay.html", func(w http.ResponseWriter, r *http.Request) {
			m.serveTemplate(w, r, "chat_overlay.html")
		})
		m.mux.HandleFunc("/static/emotes_overlay.html", func(w http.ResponseWriter, r *http.Request) {
			m.serveTemplate(w, r, "emotes_overlay.html")
		})
		m.mux.HandleFunc("/static/scenes_overlay.html", func(w http.ResponseWriter, r *http.Request) {
			m.serveTemplate(w, r, "scenes_overlay.html")
		})

		baseDir := m.config.ChatBridgeDIR
		if baseDir == "" {
			baseDir = "."
		}
		staticPath := filepath.Join(baseDir, "static")
		fs := http.FileServer(http.Dir(staticPath))
		m.mux.Handle("/static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Block directory listings and sensitive command/config files (e.g. static/chat/owner/*.json
			// containing Basic Auth headers for internal VLX APIs, or owner_lottery.txt).
			cleanRel := filepath.Clean("/" + r.URL.Path)
			lowerRel := strings.ToLower(cleanRel)
			if strings.HasSuffix(lowerRel, ".json") ||
				strings.HasSuffix(lowerRel, "owner_lottery.txt") ||
				strings.HasPrefix(lowerRel, "/chat/owner/") ||
				lowerRel == "/chat/owner" {
				http.NotFound(w, r)
				return
			}
			fullPath := filepath.Join(staticPath, filepath.FromSlash(cleanRel))
			info, err := os.Stat(fullPath)
			if err != nil || info.IsDir() {
				http.NotFound(w, r)
				return
			}
			fs.ServeHTTP(w, r)
		})))
	})

	// Build resources into locals; publish them (and mark started) atomically at
	// the end so no handler observes a half-initialized module.
	logger, _ := zap.NewProduction()

	dbConn, err := database.NewConnection(m.config.Database, logger)
	if err != nil {
		return fmt.Errorf("[ChatFlow] Database connection error: %w", err)
	}

	hub := websocket.NewHub(logger)
	go hub.Run()

	chatStaticDir := filepath.Join(m.config.ChatBridgeDIR, "static", "chat")
	cmdMap, err := twitch.ScanAudioCommands(chatStaticDir, logger)
	if err != nil {
		logger.Warn("Audio commands scan failed", zap.Error(err))
	}

	announcementsMap, err := twitch.ScanAnnouncements(chatStaticDir, logger)
	if err != nil {
		logger.Warn("Announcements scan failed", zap.Error(err))
	}

	if bool(m.config.Announce.Enable) {
		u := m.config.Announce.WebhookURL
		if u == "" || !strings.HasPrefix(u, "https://discord.com/api/webhooks/") {
			logger.Warn("Announce is enabled but webhook_url is empty or not a Discord webhook URL; announcements will not be sent",
				zap.String("webhook_url", u))
		}
	}

	ann := announcer.New(announcer.Config{
		Enable:          bool(m.config.Announce.Enable),
		WebhookURL:      m.config.Announce.WebhookURL,
		Username:        m.config.Announce.Username,
		AvatarURL:       m.config.Announce.AvatarURL,
		CombineWindow:   time.Duration(m.config.Announce.CombineWindow) * time.Second,
		TwitchEnabled:   bool(m.config.Announce.Twitch.Enable),
		YouTubeEnabled:  bool(m.config.Announce.YouTube.Enable),
		MessageTemplate: m.config.Announce.MessageTemplate,
		EndEnable:       bool(m.config.Announce.EndEnable),
		EndTemplate:     m.config.Announce.EndTemplate,
		EmbedEnable:     bool(m.config.Announce.EmbedEnable),
	}, logger)

	if dbConn != nil {
		ann.SetStore(dbConn)
		if err := dbConn.PruneAnnounceLog(7 * 24 * time.Hour); err != nil {
			logger.Warn("Failed to prune announce_log", zap.Error(err))
		}
	}

	twitchClient, err := twitch.NewClient(m.config, []string{m.config.Twitch.ChannelName}, m.config.Server.BaseURL, hub, dbConn, logger)
	if err != nil {
		logger.Error("Twitch Client init failed", zap.Error(err))
	}
	if twitchClient != nil {
		twitchClient.SetAnnouncer(ann)
		if err := twitchClient.StartMonitoring([]string{m.config.Twitch.ChannelName}); err != nil {
			logger.Error("Twitch monitoring failed", zap.Error(err))
		}
	}

	var chatClient *twitch.ChatClient
	if cmdMap != nil && (m.config.Twitch.Chat.BotUsername != "" || m.config.Twitch.Chat.ChannelToJoin != "" || m.config.Twitch.ChannelName != "") {
		chatClient = twitch.NewChatClient(m.config, hub, dbConn, cmdMap, announcementsMap, logger)
		chatClient.Start()
	}

	youtubeClient, err := youtube.NewClient(m.config, hub, dbConn, cmdMap, logger)
	if err != nil {
		logger.Error("YouTube Client init failed", zap.Error(err))
	}
	if youtubeClient != nil {
		youtubeClient.SetAnnouncer(ann)
		youtubeClient.Start()
	}

	if chatClient != nil && youtubeClient != nil {
		youtubeClient.SetPresence(chatClient.Presence())
	}

	m.mu.Lock()
	m.logger = logger
	m.db = dbConn
	m.hub = hub
	m.twitchClient = twitchClient
	m.chatClient = chatClient
	m.youtubeClient = youtubeClient
	m.started = true
	m.mu.Unlock()

	log.Println("[ChatFlow] Started successfully.")
	return nil
}

// ReloadCommands scans static/chat and hot-reloads commands into the active
// Twitch and YouTube chat clients without restarting the module.
func (m *Module) ReloadCommands() (int, error) {
	m.mu.RLock()
	logger := m.logger
	cc := m.chatClient
	yc := m.youtubeClient
	m.mu.RUnlock()

	if logger == nil {
		logger, _ = zap.NewProduction()
	}

	baseDir := m.config.ChatBridgeDIR
	if baseDir == "" {
		baseDir = "."
	}
	chatStaticDir := filepath.Join(baseDir, "static", "chat")

	cmdMap, err := twitch.ScanAudioCommands(chatStaticDir, logger)
	if err != nil {
		return 0, err
	}
	annMap, err := twitch.ScanAnnouncements(chatStaticDir, logger)
	if err != nil && logger != nil {
		logger.Warn("Announcements scan failed during ReloadCommands", zap.Error(err))
	}

	if cc != nil {
		cc.UpdateCommands(cmdMap, annMap)
	}
	if yc != nil {
		yc.UpdateCommands(cmdMap)
	}

	return len(cmdMap), nil
}

// BroadcastOverlay broadcasts a JSON payload to the overlay WebSocket hub if ChatFlow is running.
func (m *Module) BroadcastOverlay(payload interface{}) {
	started, hub, _, _ := m.state()
	if started && hub != nil {
		hub.BroadcastJSON(payload)
	}
}

// TriggerTestAlert plays the test alert audio and broadcasts a test alert event to the HTML overlay.
func (m *Module) TriggerTestAlert() {
	started, hub, _, _ := m.state()
	htmlEnabled := bool(m.config.Overlay.Enable) && bool(m.config.Overlay.Alerts.HTML)
	if started && hub != nil && htmlEnabled {
		hub.BroadcastJSON(map[string]interface{}{
			"type":      "twitch_follow",
			"user_name": "TestAlert",
		})
	}
	streamingEnabled := bool(m.config.Overlay.Enable) && bool(m.config.Overlay.Alerts.Streaming)
	discordEnabled := bool(m.config.Overlay.Enable) && bool(m.config.Overlay.Alerts.Discord)
	if !streamingEnabled && !discordEnabled {
		return
	}
	go func() {
		baseDir := m.config.ChatBridgeDIR
		if baseDir == "" {
			baseDir = "."
		}
		fullPath := filepath.Join(baseDir, "static", "alerts", "alert.mp3")
		if err := audio.DecodeMediaToPCM("test_alert", fullPath, streamingEnabled, discordEnabled, m.config.Overlay.Alerts.Volume); err != nil {
			log.Printf("[ChatFlow] Error decoding alert: %v", err)
		}
	}()
}

// Stop cleanly shuts down the ChatFlow components.
func (m *Module) Stop() error {
	log.Println("[ChatFlow] Stopping module...")

	m.mu.Lock()
	m.started = false
	chatClient := m.chatClient
	youtubeClient := m.youtubeClient
	db := m.db
	hub := m.hub
	twitchClient := m.twitchClient
	m.chatClient = nil
	m.youtubeClient = nil
	m.twitchClient = nil
	m.hub = nil
	m.db = nil
	m.logger = nil
	m.mu.Unlock()

	if chatClient != nil {
		chatClient.Stop()
	}

	if youtubeClient != nil {
		youtubeClient.Stop()
	}

	if twitchClient != nil {
		twitchClient.Stop()
	}

	if hub != nil {
		// Stop the WebSocket hub alongside other teardowns.
		hub.Stop()
	}

	if db != nil {
		db.Close()
		log.Println("[ChatFlow] Database disconnected successfully.")
	}

	log.Println("[ChatFlow] Stopped successfully.")
	return nil
}

// Name returns the module identifier.
func (m *Module) Name() string {
	return "ChatFlow"
}

func (m *Module) serveTemplate(w http.ResponseWriter, r *http.Request, filename string) {
	started, _, logger, _ := m.state()
	if !started || logger == nil {
		http.Error(w, "ChatFlow not running", http.StatusServiceUnavailable)
		return
	}

	websocketPath := m.config.Server.WebsocketPath
	pathPrefix := m.config.Server.PathPrefix
	if r.Header.Get("X-Forwarded-For") == "" && r.Header.Get("X-Real-IP") == "" && r.Header.Get("X-Forwarded-Host") == "" {
		pathPrefix = ""
	}

	// Determine volume based on template filename, default to 100 if not set or invalid
	vol := 100
	switch filename {
	case "alerts_overlay.html":
		vol = m.config.Overlay.Alerts.Volume
	case "chat_overlay.html":
		vol = m.config.Overlay.Chat.Volume
	case "scenes_overlay.html":
		vol = m.config.Overlay.Scenes.Volume
	}

	publicWsPath := path.Join(pathPrefix, websocketPath)
	publicAssetPrefix := pathPrefix

	if vol < 0 {
		vol = 100
	}

	data := struct {
		WebsocketPath string
		AssetPrefix   string
		Volume        int // Injected volume
	}{
		WebsocketPath: publicWsPath,
		AssetPrefix:   publicAssetPrefix,
		Volume:        vol,
	}

	baseDir := m.config.ChatBridgeDIR
	if baseDir == "" {
		baseDir = "."
	}
	fp := filepath.Join(baseDir, "static", filename)
	tmpl, err := template.ParseFiles(fp)
	if err != nil {
		logger.Error("Failed to parse template", zap.String("file", filename), zap.Error(err))
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.Execute(w, data); err != nil {
		logger.Error("Failed to execute template", zap.String("file", filename), zap.Error(err))
	}
}
