package twitch

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/events"
	"VLX_ChatBridge/internal/modules/chatflow/audio"
	"VLX_ChatBridge/internal/modules/chatflow/database"
	"VLX_ChatBridge/internal/modules/chatflow/websocket"

	"github.com/gempir/go-twitch-irc/v4"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

var loopbackWebhookClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	},
}

var defaultWebhookClient = &http.Client{
	Timeout: 15 * time.Second,
}

// DoWebhookRequest executes a multi_action HTTP request, allowing self-signed TLS
// certificates when targeting loopback or private addresses (such as the local
// VLX_FrameFlow Server relay on 127.0.0.1:9090 or VPN tunnel 10.x.x.x).
func DoWebhookRequest(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil {
		host := req.URL.Hostname()
		if host == "localhost" {
			return loopbackWebhookClient.Do(req)
		}
		if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
			return loopbackWebhookClient.Do(req)
		}
	}
	return defaultWebhookClient.Do(req)
}

// ExecuteMultiActions runs a multi_action command's actions sequentially inside a
// single background goroutine. Each action map is shallow-cloned before enrichment
// so concurrent invocations never race on shared cached CommandData maps.
func ExecuteMultiActions(actions []ActionPayload, commandName string, isBroadcaster bool, broadcastOverlay func(any), logger *zap.Logger) {
	if len(actions) == 0 {
		return
	}
	snapshot := make([]ActionPayload, len(actions))
	for i, a := range actions {
		cp := make(ActionPayload, len(a)+3)
		for k, v := range a {
			cp[k] = v
		}
		snapshot[i] = cp
	}
	go ExecuteMultiActionsSync(snapshot, commandName, isBroadcaster, broadcastOverlay, logger)
}

// ExecuteMultiActionsSync executes a pre-cloned slice of multi_action payloads in
// deterministic sequential order (IPC broadcasts and HTTP webhooks).
func ExecuteMultiActionsSync(actions []ActionPayload, commandName string, isBroadcaster bool, broadcastOverlay func(any), logger *zap.Logger) {
	if logger == nil {
		logger = zap.NewNop()
	}
	for _, raw := range actions {
		action := make(ActionPayload, len(raw)+3)
		for k, v := range raw {
			action[k] = v
		}
		transport, _ := action["transport"].(string)

		switch transport {
		case "ipc":
			action["is_broadcaster"] = isBroadcaster
			action["command"] = "!" + commandName
			action["type"] = "ipc_control"

			if broadcastOverlay != nil {
				// hub.BroadcastJSON already pushes the serialized payload onto
				// events.ControlBroadcastChan; avoid dispatching a duplicate copy.
				broadcastOverlay(action)
			} else if outData, err := json.Marshal(action); err == nil {
				select {
				case events.ControlBroadcastChan <- outData:
				default:
				}
			}

		case "webhook":
			method, _ := action["method"].(string)
			targetURL, _ := action["url"].(string)
			if method == "" || targetURL == "" {
				continue
			}

			var reqBody io.Reader
			if bodyData, ok := action["payload"]; ok {
				jsonBody, _ := json.Marshal(bodyData)
				reqBody = bytes.NewBuffer(jsonBody)
			}

			req, err := http.NewRequest(method, targetURL, reqBody)
			if err != nil {
				logger.Error("Failed to create multi_action http request", zap.String("command", commandName), zap.Error(err))
				continue
			}

			if headers, ok := action["headers"].(map[string]interface{}); ok {
				for k, v := range headers {
					if valStr, isStr := v.(string); isStr {
						req.Header.Set(k, valStr)
					}
				}
			}
			if req.Header.Get("Content-Type") == "" {
				req.Header.Set("Content-Type", "application/json")
			}

			resp, err := DoWebhookRequest(req)
			if err != nil {
				logger.Error("Failed to execute multi_action http request", zap.String("command", commandName), zap.Error(err))
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			logger.Info("Multi-action HTTP request fired", zap.String("command", commandName), zap.String("url", targetURL), zap.Int("status", resp.StatusCode))
		}
	}
}

// Permission constants
const (
	PermissionEveryone   = "everyone"   // Public/Followers
	PermissionSubscriber = "subscriber" // Paid Subscribers
	PermissionVIP        = "vip"        // VIP/Mods
	PermissionOwner      = "owner"      // Broadcaster Only
)

type ActionPayload map[string]interface{}

type CommandData struct {
	Filename          string
	Permission        string
	MediaType         string // "audio", "video", or "multi_action"
	IsBroadcasterOnly bool
	Description       string
	AutoDelete        bool
	Actions           []ActionPayload
}

type AudioCommandsMap map[string]CommandData

// AnnouncementData holds metadata and content for text announcements
type AnnouncementData struct {
	CommandName string
	Interval    int // in minutes
	Content     string
}

type AnnouncementsMap map[string]AnnouncementData

// ChatClient handles Twitch IRC connection
type ChatClient struct {
	mu                     sync.RWMutex
	config                 *config.Config
	db                     *database.DB
	hub                    *websocket.Hub
	client                 *twitch.Client
	commands               AudioCommandsMap
	announcements          AnnouncementsMap
	cachedCmdList          string
	lastUsage              map[string]time.Time // Tracks command cooldowns
	cooldownDuration       time.Duration        // Configured cooldown
	logger                 *zap.Logger
	sayLimiter             *rate.Limiter // Rate limiter for outgoing chat messages
	quit                   chan struct{}
	tokenMu                sync.Mutex
	broadcasterToken       string
	broadcasterTokenExpiry time.Time

	// Built-in feature state (lottery / followage / presence).
	presence      *PresenceTracker
	lottery       *Lottery
	broadcasterID string // cached numeric ID of the broadcaster channel

	// First-chatter float (emote wall): tracks who has chatted this session.
	firstChatters *FirstChatterTracker
}

// UpdateCommands safely updates the command and announcement maps at runtime
func (c *ChatClient) UpdateCommands(cmds AudioCommandsMap, anns AnnouncementsMap) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.commands = cmds
	c.announcements = anns
	c.cachedCmdList = c.formatCommandList()
	c.logger.Info("ChatClient commands and announcements updated via hot reload")
}

// ChatAlertPayload defines the JSON sent to the overlay
type ChatAlertPayload struct {
	Type           string `json:"type"`
	Filename       string `json:"filename"`
	MediaType      string `json:"media_type"`
	Command        string `json:"command,omitempty"`
	IsBroadcaster  bool   `json:"is_broadcaster,omitempty"`
	IsOwnerCommand bool   `json:"is_owner_command"`
}

type EmoteWallPayload struct {
	Type   string   `json:"type"`
	Emotes []string `json:"emotes"`
}

// NewChatClient initializes the ChatClient with dependencies and rate limiters.
func NewChatClient(cfg *config.Config, hub *websocket.Hub, db *database.DB, commands AudioCommandsMap, announcements AnnouncementsMap, logger *zap.Logger) *ChatClient {
	// Set default cooldown if invalid
	cd := cfg.Twitch.Chat.CommandCooldown
	if cd <= 0 {
		cd = 15
	}

	// Initialize Rate Limiter for outgoing messages.
	// Twitch limits: 20/30s for users, 100/30s for mods.
	// We use a conservative bucket: 1 message per second, burst of 5.
	limiter := rate.NewLimiter(rate.Every(time.Second), 5)

	client := &ChatClient{
		config:           cfg,
		db:               db,
		hub:              hub,
		commands:         commands,
		announcements:    announcements,
		lastUsage:        make(map[string]time.Time),
		cooldownDuration: time.Duration(cd) * time.Second,
		logger:           logger,
		sayLimiter:       limiter,
		quit:             make(chan struct{}),
		presence:         NewPresenceTracker(),
		lottery:          newLottery(),
		firstChatters:    NewFirstChatterTracker(),
	}
	client.cachedCmdList = client.formatCommandList()
	return client
}

// scanCommandFolder processes a single permission folder and adds valid media commands to the map.
func scanCommandFolder(baseDir, folderName, permission string, commands AudioCommandsMap, logger *zap.Logger) {
	fullPath := filepath.Join(baseDir, folderName)

	if _, err := os.Stat(fullPath); os.IsNotExist(err) {
		return
	}

	files, err := os.ReadDir(fullPath)
	if err != nil {
		logger.Warn("Could not read command folder", zap.String("path", fullPath), zap.Error(err))
		return
	}

	for _, file := range files {
		if file.IsDir() {
			continue
		}

		filename := file.Name()
		ext := strings.ToLower(filepath.Ext(filename))
		commandName := strings.ToLower(strings.TrimSuffix(filename, ext))

		isBroadcasterOnly := false
		if strings.HasPrefix(commandName, "owner_") {
			isBroadcasterOnly = true
			commandName = strings.TrimPrefix(commandName, "owner_")
		}
		if permission == PermissionOwner {
			isBroadcasterOnly = true
		}

		var mediaType string
		var autoDelete bool
		var actions []ActionPayload
		var description string

		switch ext {
		case ".mp3", ".wav", ".ogg":
			mediaType = "audio"
		case ".mp4", ".webm":
			mediaType = "video"
		case ".json":
			contentBytes, err := os.ReadFile(filepath.Join(fullPath, filename))
			if err != nil {
				logger.Warn("Failed to read JSON command file", zap.String("filename", filename), zap.Error(err))
				continue
			}

			var multiAction struct {
				AutoDelete  bool            `json:"auto_delete"`
				Description string          `json:"description"`
				Actions     []ActionPayload `json:"actions"`
			}

			if err := json.Unmarshal(contentBytes, &multiAction); err == nil && len(multiAction.Actions) > 0 {
				actions = multiAction.Actions
				autoDelete = multiAction.AutoDelete
				description = multiAction.Description
				mediaType = "multi_action"
			} else if err := json.Unmarshal(contentBytes, &actions); err == nil && len(actions) > 0 {
				mediaType = "multi_action"
			} else {
				logger.Warn("Invalid JSON in command file", zap.String("filename", filename), zap.Error(err))
				continue
			}
		default:
			continue
		}

		relativePath := folderName + "/" + filename

		if _, exists := commands[commandName]; exists {
			logger.Warn("Duplicate command detected, skipping", zap.String("command", commandName), zap.String("path", relativePath))
		} else {
			commands[commandName] = CommandData{
				Filename:          relativePath,
				Permission:        permission,
				MediaType:         mediaType,
				IsBroadcasterOnly: isBroadcasterOnly,
				Description:       description,
				AutoDelete:        autoDelete,
				Actions:           actions,
			}
		}
	}
}

// ScanAnnouncements scans the announcements folder and parses .txt files.
func ScanAnnouncements(baseDir string, logger *zap.Logger) (AnnouncementsMap, error) {
	fullPath := filepath.Join(baseDir, "announcements")

	if _, err := os.Stat(fullPath); os.IsNotExist(err) {
		return nil, nil // Gracefully handle if directory doesn't exist
	}

	files, err := os.ReadDir(fullPath)
	if err != nil {
		logger.Warn("Could not read announcements folder", zap.String("path", fullPath), zap.Error(err))
		return nil, err
	}

	announcements := make(AnnouncementsMap)

	for _, file := range files {
		if file.IsDir() {
			continue
		}

		filename := file.Name()
		if strings.ToLower(filepath.Ext(filename)) != ".txt" {
			continue
		}

		baseName := strings.TrimSuffix(filename, filepath.Ext(filename))
		parts := strings.Split(baseName, "_")
		if len(parts) != 2 {
			logger.Warn("Invalid announcement filename format, expected <command>_<interval>.txt", zap.String("filename", filename))
			continue
		}

		commandName := strings.ToLower(parts[0])

		interval, err := strconv.Atoi(parts[1])
		if err != nil {
			logger.Warn("Invalid interval in announcement filename", zap.String("filename", filename), zap.Error(err))
			continue
		}

		contentBytes, err := os.ReadFile(filepath.Join(fullPath, filename))
		if err != nil {
			logger.Warn("Failed to read announcement file", zap.String("filename", filename), zap.Error(err))
			continue
		}
		content := strings.TrimSpace(string(contentBytes))
		if content == "" {
			logger.Warn("Announcement file is empty", zap.String("filename", filename))
			continue
		}

		if _, exists := announcements[commandName]; exists {
			logger.Warn("Duplicate announcement command detected, skipping", zap.String("command", commandName), zap.String("filename", filename))
		} else {
			announcements[commandName] = AnnouncementData{
				CommandName: commandName,
				Interval:    interval,
				Content:     content,
			}
		}
	}

	return announcements, nil
}

// ScanAudioCommands recursively scans command folders in deterministic
// priority order (owner > vips > subscribers > everyone) to build the command map.
func ScanAudioCommands(baseDir string, logger *zap.Logger) (AudioCommandsMap, error) {
	commands := make(AudioCommandsMap)

	folders := []struct {
		name       string
		permission string
	}{
		{"owner", PermissionOwner},
		{"vips", PermissionVIP},
		{"subscribers", PermissionSubscriber},
		{"everyone", PermissionEveryone},
	}

	for _, f := range folders {
		scanCommandFolder(baseDir, f.name, f.permission, commands, logger)
	}

	return commands, nil
}

// startAnnouncementTimers initializes background tickers for each announcement with an interval > 0.
func (c *ChatClient) startAnnouncementTimers() {
	c.mu.RLock()
	for _, ann := range c.announcements {
		if ann.Interval > 0 {
			go func(announcement AnnouncementData) {
				ticker := time.NewTicker(time.Duration(announcement.Interval) * time.Minute)
				defer ticker.Stop()

				for {
					select {
					case <-c.quit:
						return
					case <-ticker.C:
						if err := c.sayLimiter.Wait(context.Background()); err != nil {
							c.logger.Warn("Rate limit exceeded for automatic announcement", zap.String("command", announcement.CommandName), zap.Error(err))
							continue
						}

						// Re-read announcement content to get hot-reloaded content
						c.mu.RLock()
						latestAnn, exists := c.announcements[announcement.CommandName]
						c.mu.RUnlock()

						if !exists {
							// Announcement was removed during hot reload, stop the ticker
							return
						}

						channelToJoin := c.config.Twitch.Chat.ChannelToJoin
						if channelToJoin == "" {
							channelToJoin = c.config.Twitch.ChannelName
						}

						c.client.Say(channelToJoin, latestAnn.Content)
						c.logger.Info("Sent automatic announcement", zap.String("command", latestAnn.CommandName))
					}
				}
			}(ann)
		}
	}
	c.mu.RUnlock()
}

func (c *ChatClient) getValidToken(userID string) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()

	creds, err := c.db.GetTwitchCredentials(userID)
	if err != nil {
		return "", fmt.Errorf("credentials not found for user %s: %v", userID, err)
	}

	// If token is valid for at least 5 more minutes, use it
	if time.Now().Add(5 * time.Minute).Before(creds.ExpiresAt) {
		return creds.AccessToken, nil
	}

	// Token expired, attempt refresh
	reqURL := "https://id.twitch.tv/oauth2/token"
	form := url.Values{}
	form.Set("client_id", c.config.Twitch.ClientID)
	form.Set("client_secret", c.config.Twitch.ClientSecret)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", creds.RefreshToken)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		if resp != nil {
			resp.Body.Close()
		}
		return "", fmt.Errorf("failed to refresh token from Twitch API")
	}
	defer resp.Body.Close()

	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	creds.AccessToken = result.AccessToken
	if result.RefreshToken != "" {
		creds.RefreshToken = result.RefreshToken
	}
	creds.ExpiresAt = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)

	// Save back to DB
	if err := c.db.UpsertTwitchCredentials(creds); err != nil {
		c.logger.Error("Failed to persist refreshed Twitch credentials", zap.String("user_id", userID), zap.Error(err))
	}

	return creds.AccessToken, nil
}

// Stop gracefully disconnects the Twitch IRC client and stops background timers.
func (c *ChatClient) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()

	select {
	case <-c.quit:
		// Already closed
	default:
		close(c.quit)
	}

	if c.client != nil {
		c.client.Disconnect()
	}
}

// Start initiates the Twitch IRC connection.
func (c *ChatClient) Start() {
	c.logger.Info("Connecting to Twitch IRC...")

	botUsername := c.config.Twitch.Chat.BotUsername
	botOAuthToken := c.config.Twitch.Chat.BotToken
	channelToJoin := c.config.Twitch.Chat.ChannelToJoin
	if channelToJoin == "" {
		channelToJoin = c.config.Twitch.ChannelName
	}

	resolveBotToken := func() string {
		if c.config.Twitch.Chat.BotID != "" {
			dbToken, err := c.getValidToken(c.config.Twitch.Chat.BotID)
			if err == nil && dbToken != "" {
				return "oauth:" + dbToken
			}
			c.logger.Warn("Failed to get bot token from DB, falling back to static config token", zap.Error(err))
		}
		return botOAuthToken
	}

	c.client = twitch.NewClient(botUsername, resolveBotToken())
	// Force port 443 (SSL)
	c.client.IrcAddress = "irc.chat.twitch.tv:443"

	c.client.OnPrivateMessage(c.handlePrivateMessage)

	c.client.OnConnect(func() {
		c.logger.Info("Connected to IRC channel", zap.String("channel", channelToJoin))
	})

	c.client.Join(channelToJoin)

	// Background reconnection loop
	go func() {
		timer := time.NewTimer(0)
		<-timer.C // Drain it immediately

		for {
			select {
			case <-c.quit:
				return
			default:
			}

			if err := c.client.Connect(); err != nil {
				c.logger.Error("IRC Connection failed. Retrying in 10s...", zap.Error(err))
			} else {
				c.logger.Warn("IRC connection closed cleanly; reconnecting in 10s...")
			}
			// Refresh OAuth token before next reconnect attempt so expired tokens recover automatically
			if refreshed := resolveBotToken(); refreshed != "" {
				c.client.SetIRCToken(refreshed)
			}
			timer.Reset(10 * time.Second)
			select {
			case <-c.quit:
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()

	// Start background timers for announcements
	c.startAnnouncementTimers()
}

func (c *ChatClient) handlePrivateMessage(message twitch.PrivateMessage) {
	// Any chat message is a live-presence signal for the lottery watch-check.
	if c.presence != nil {
		c.presence.Touch(message.User.Name)
	}
	// Float the username the first time this user chats this session.
	c.handleFirstChatter(message)
	c.handleEmoteWall(message)
	c.handleCommand(message)
}

func (c *ChatClient) handleEmoteWall(message twitch.PrivateMessage) {
	// 1. EMOTE WALL (Broadcasts valid emotes to WebSocket)
	if len(message.Emotes) > 0 {
		totalCount := 0
		for _, emote := range message.Emotes {
			totalCount += emote.Count
		}

		emoteURLs := make([]string, 0, totalCount)
		for _, emote := range message.Emotes {
			// Twitch CDN URL format 3.0 (Scale)
			url := "https://static-cdn.jtvnw.net/emoticons/v2/" + emote.ID + "/default/dark/3.0"
			for i := 0; i < emote.Count; i++ {
				emoteURLs = append(emoteURLs, url)
			}
		}

		if len(emoteURLs) > 0 {
			payload := EmoteWallPayload{
				Type:   "emote_wall",
				Emotes: emoteURLs,
			}

			htmlEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Emotes.HTML)

			if htmlEnabled {
				c.hub.BroadcastJSON(payload)
			}
		}
	}
}

type commandLookupResult struct {
	annData  AnnouncementData
	isAnn    bool
	cmdData  CommandData
	exists   bool
	lastUsed time.Time
	ok       bool
}

func (c *ChatClient) lookupCommand(commandName string) commandLookupResult {
	c.mu.RLock()
	defer c.mu.RUnlock()

	annData, isAnn := c.announcements[commandName]
	cmdData, exists := c.commands[commandName]
	lastUsed, ok := c.lastUsage[commandName]

	return commandLookupResult{
		annData:  annData,
		isAnn:    isAnn,
		cmdData:  cmdData,
		exists:   exists,
		lastUsed: lastUsed,
		ok:       ok,
	}
}

func (c *ChatClient) handleCommand(message twitch.PrivateMessage) {
	// 2. Check for Command Prefix
	if !strings.HasPrefix(message.Message, "!") {
		return
	}

	commandName, _, _ := strings.Cut(message.Message[1:], " ")
	commandName = strings.ToLower(commandName)

	// 3. LIST COMMANDS Logic (!commands)
	if commandName == "commands" || commandName == "comandi" {
		c.handleListCommands(message.Channel)
		return
	}

	lookup := c.lookupCommand(commandName)

	// 4. ANNOUNCEMENT COMMAND Logic (Manual Trigger)
	if lookup.isAnn {
		c.processAnnouncement(commandName, message, lookup)
		return
	}

	// 5. MEDIA COMMAND Logic
	if lookup.exists {
		c.processMediaCommand(commandName, message, lookup)
	}

	// 6. SCENE COMMAND Logic (!scene <name>)
	if commandName == "scene" {
		c.handleSceneCommand(message)
	}

	// 7. BUILT-IN COMMANDS (registered in code, listed in !commands)
	switch commandName {
	case BuiltinFollowage:
		c.handleFollowageCommand(message)
	case BuiltinLottery:
		c.handleLotteryCommand(message)
	}
}

func (c *ChatClient) handleSceneCommand(message twitch.PrivateMessage) {
	// Requires Mod or Broadcaster permission
	if !c.hasPermission(message.User, PermissionVIP) {
		c.logger.Warn("Unauthorized attempt to change scene", zap.String("user", message.User.Name))
		return
	}

	parts := strings.SplitN(strings.TrimSpace(message.Message), " ", 2)
	if len(parts) < 2 {
		c.logger.Info("Scene command missing scene name argument", zap.String("user", message.User.Name))
		return
	}

	sceneName := strings.TrimSpace(parts[1])
	if sceneName == "" || strings.ContainsAny(sceneName, `/\`) || strings.Contains(sceneName, "..") {
		c.logger.Warn("Rejected unsafe scene name", zap.String("scene", sceneName), zap.String("user", message.User.Name))
		return
	}

	payload := map[string]interface{}{
		"type":       "scene_change",
		"scene_name": sceneName,
	}

	// Evaluate master switches
	scenesMasterEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Scenes.Enable)

	// Broadcast to WebSocket if Scenes overlay HTML is enabled
	if scenesMasterEnabled && bool(c.config.Overlay.Scenes.HTML) {
		c.hub.BroadcastJSON(payload)
	}

	streamingEnabled := scenesMasterEnabled && bool(c.config.Overlay.Scenes.Streaming)
	discordEnabled := scenesMasterEnabled && bool(c.config.Overlay.Scenes.Discord)

	if streamingEnabled || discordEnabled {
		chatDir := filepath.Clean(filepath.Join(c.config.ChatBridgeDIR, "static", "chat"))
		extensions := []string{".mp3", ".wav", ".mp4", ".webm"}
		for _, ext := range extensions {
			filePath := filepath.Clean(filepath.Join(chatDir, filepath.Base(sceneName)+ext))
			rel, relErr := filepath.Rel(chatDir, filePath)
			if relErr != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			if _, err := os.Stat(filePath); err == nil {
				go audio.PlayAlert("scene_change_"+sceneName, filePath, streamingEnabled, discordEnabled, c.config.Overlay.Scenes.Volume)
				break
			}
		}
	}

	// Also broadcast globally so other modules (like Connector) can hook into it
	outData, err := json.Marshal(payload)
	if err == nil {
		select {
		case events.ControlBroadcastChan <- outData:
		default:
		}
	}

	c.logger.Info("Scene change triggered via chat", zap.String("scene", sceneName), zap.String("user", message.User.Name))
}

func (c *ChatClient) processAnnouncement(commandName string, message twitch.PrivateMessage, lookup commandLookupResult) {
	if !c.hasPermission(message.User, PermissionVIP) { // Requires VIP/Mod/Broadcaster
		return
	}

	// Cooldown check for announcements
	if lookup.ok {
		if time.Since(lookup.lastUsed) < c.cooldownDuration {
			c.logger.Info("Announcement on cooldown", zap.String("command", commandName), zap.String("user", message.User.Name))
			return
		}
	}

	c.mu.Lock()
	c.lastUsage[commandName] = time.Now()
	c.mu.Unlock()

	if err := c.sayLimiter.Wait(context.Background()); err != nil {
		c.logger.Warn("Rate limit exceeded for manual announcement", zap.String("command", commandName), zap.Error(err))
		return
	}
	c.client.Say(message.Channel, lookup.annData.Content)
	c.logger.Info("Manual announcement triggered", zap.String("command", commandName), zap.String("user", message.User.Name))
}

func (c *ChatClient) processMediaCommand(commandName string, message twitch.PrivateMessage, lookup commandLookupResult) {
	// Permission check
	if !c.hasPermission(message.User, lookup.cmdData.Permission) {
		return
	}

	_, isBroadcaster := message.User.Badges["broadcaster"]

	if lookup.cmdData.IsBroadcasterOnly && !isBroadcaster {
		c.logger.Warn("Unauthorized access attempt to owner command", zap.String("command", commandName), zap.String("user", message.User.Name))
		return
	}

	// --- COOLDOWN CHECK ---
	if lookup.ok {
		if time.Since(lookup.lastUsed) < c.cooldownDuration {
			c.logger.Info("Command on cooldown", zap.String("command", commandName), zap.String("user", message.User.Name))
			return
		}
	}

	c.mu.Lock()
	c.lastUsage[commandName] = time.Now()
	c.mu.Unlock()
	// ----------------------

	c.logger.Info("Command triggered", zap.String("command", commandName), zap.String("user", message.User.Name))

	if lookup.cmdData.AutoDelete {
		go func() {
			reqURL := fmt.Sprintf(
				"https://api.twitch.tv/helix/moderation/chat?broadcaster_id=%s&moderator_id=%s&message_id=%s",
				url.QueryEscape(message.RoomID),
				url.QueryEscape(message.RoomID),
				url.QueryEscape(message.ID),
			)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, nil)
			if err != nil {
				c.logger.Error("Failed to create delete message request", zap.String("command", commandName), zap.Error(err))
				return
			}

			authToken, err := c.getValidToken(message.RoomID)
			if err != nil {
				c.logger.Error("Failed to get valid broadcaster token. Cannot delete message.", zap.String("command", commandName), zap.Error(err))
				return
			}

			req.Header.Set("Authorization", "Bearer "+authToken)
			req.Header.Set("Client-Id", c.config.Twitch.ClientID)

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				c.logger.Error("Failed to execute delete message request", zap.String("command", commandName), zap.Error(err))
				return
			}
			defer resp.Body.Close()

			if resp.StatusCode >= 400 {
				c.logger.Error("Twitch API error on delete message", zap.String("command", commandName), zap.Int("status", resp.StatusCode))
			}
		}()
	}

	if lookup.cmdData.MediaType == "multi_action" {
		ExecuteMultiActions(lookup.cmdData.Actions, commandName, isBroadcaster, func(v any) { _ = c.hub.BroadcastJSON(v) }, c.logger)
		return
	}

	payload := ChatAlertPayload{
		Type:           "sound_command",
		Filename:       lookup.cmdData.Filename,
		MediaType:      lookup.cmdData.MediaType,
		Command:        "!" + commandName,
		IsBroadcaster:  isBroadcaster,
		IsOwnerCommand: lookup.cmdData.IsBroadcasterOnly,
	}

	htmlEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Chat.HTML)
	streamingEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Chat.Streaming)
	discordEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Chat.Discord)

	if htmlEnabled {
		c.hub.BroadcastJSON(payload)
	}

	if streamingEnabled || discordEnabled {
		fullPath := filepath.Join(c.config.ChatBridgeDIR, "static", "chat", lookup.cmdData.Filename)
		go audio.PlayAlert("chat_command_"+commandName, fullPath, streamingEnabled, discordEnabled, c.config.Overlay.Chat.Volume)
	}
}

// handleListCommands constructs and sends the list of available commands.
func (c *ChatClient) handleListCommands(channel string) {
	// Check outgoing rate limit before sending
	if err := c.sayLimiter.Wait(context.Background()); err != nil {
		c.logger.Warn("Rate limit exceeded for outgoing message", zap.Error(err))
		return
	}

	c.mu.RLock()
	cmdList := c.cachedCmdList
	c.mu.RUnlock()

	c.client.Say(channel, cmdList)
}

// formatCommandList groups and formats the available commands by permission.
func (c *ChatClient) formatCommandList() string {
	var everyone []string
	var subs []string
	var vips []string

	for name, data := range c.commands {
		cmd := "!" + name
		switch data.Permission {
		case PermissionEveryone:
			everyone = append(everyone, cmd)
		case PermissionSubscriber:
			subs = append(subs, cmd)
		case PermissionVIP:
			vips = append(vips, cmd)
		}
	}

	sort.Strings(everyone)
	sort.Strings(subs)
	sort.Strings(vips)

	var sb strings.Builder

	if len(everyone) > 0 {
		sb.WriteString(strings.Join(everyone, ", "))
	}

	if len(subs) > 0 {
		if sb.Len() > 0 {
			sb.WriteString(" / ")
		}
		sb.WriteString("Subscribers: ")
		sb.WriteString(strings.Join(subs, ", "))
	}

	if len(vips) > 0 {
		if sb.Len() > 0 {
			sb.WriteString(" / ")
		}
		sb.WriteString("Vips: ")
		sb.WriteString(strings.Join(vips, ", "))
	}

	// Append built-in commands so they show up under !commands.
	builtins := []string{"!" + BuiltinFollowage, "!" + BuiltinLottery}
	if sb.Len() > 0 {
		sb.WriteString(" / ")
	}
	sb.WriteString("Built-in: ")
	sb.WriteString(strings.Join(builtins, ", "))

	response := sb.String()
	if response == "" {
		response = "No active commands found."
	}
	return response
}

// hasPermission checks Twitch badges against required level
func (c *ChatClient) hasPermission(user twitch.User, requiredLevel string) bool {
	// Broadcasters always have full permissions
	if _, ok := user.Badges["broadcaster"]; ok {
		return true
	}
	// Owner-only commands strictly require the broadcaster badge (not moderators)
	if requiredLevel == PermissionOwner {
		return false
	}
	if _, ok := user.Badges["moderator"]; ok {
		return true
	}

	switch requiredLevel {
	case PermissionEveryone:
		return true
	case PermissionSubscriber:
		// Checks for sub or founder badge
		_, isSub := user.Badges["subscriber"]
		_, isFounder := user.Badges["founder"]
		return isSub || isFounder
	case PermissionVIP:
		_, isVIP := user.Badges["vip"]
		return isVIP
	default:
		return false
	}
}

// Presence returns the shared presence tracker (used to share live-activity
// signals with other ingestion paths such as YouTube).
func (c *ChatClient) Presence() *PresenceTracker {
	return c.presence
}
