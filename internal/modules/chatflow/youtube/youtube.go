package youtube

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/modules/chatflow/announcer"
	"VLX_ChatBridge/internal/modules/chatflow/audio"
	"VLX_ChatBridge/internal/modules/chatflow/database"
	"VLX_ChatBridge/internal/modules/chatflow/twitch"
	"VLX_ChatBridge/internal/modules/chatflow/websocket"

	"go.uber.org/zap"
	"golang.org/x/time/rate" // Rate Limiting Package
	"google.golang.org/api/option"
	"google.golang.org/api/youtube/v3"
)

// ErrNoActiveStream is returned by fetchActiveVideoID when the channel has no
// active live broadcast. Used by end-detection to avoid false positives from
// transient API errors (sentinel instead of substring matching).
var ErrNoActiveStream = errors.New("no active live stream")

const (
	MinPollingInterval     = 5
	MaxPollingInterval     = 60
	DefaultPollingInterval = 5
)

// reinitMinInterval caps offline Search.List polling (100 YouTube Data API v3
// quota units per call) so an idle offline service stays well under the 10,000
// units/day default quota (96 calls/day = 9,600 max, or ~7,200 at 20m).
var reinitMinInterval = 15 * time.Minute

type Client struct {
	config          *config.Config
	service         *youtube.Service
	channelID       string
	apiKey          string
	pollingInterval time.Duration
	hub             *websocket.Hub
	db              *database.DB
	cmdMu           sync.RWMutex
	commands        twitch.AudioCommandsMap
	lastUsage       map[string]time.Time
	cooldown        time.Duration
	logger          *zap.Logger
	limiter         *rate.Limiter // Rate Limiter
	stopChan        chan struct{}
	stopOnce        sync.Once
	presence        *twitch.PresenceTracker
	announcer       *announcer.Announcer
	lastVideoTitle  string
}

// SetAnnouncer attaches the go-live/end announcer (optional).
func (c *Client) SetAnnouncer(a *announcer.Announcer) {
	if c == nil {
		return
	}
	c.announcer = a
}

// UpdateCommands safely updates the active YouTube audio/action command map at runtime.
func (c *Client) UpdateCommands(cmds twitch.AudioCommandsMap) {
	if c == nil {
		return
	}
	c.cmdMu.Lock()
	c.commands = cmds
	c.cmdMu.Unlock()
	if c.logger != nil {
		c.logger.Info("YouTube commands updated via hot reload")
	}
}

func NewClient(cfg *config.Config, hub *websocket.Hub, db *database.DB, commands twitch.AudioCommandsMap, logger *zap.Logger) (*Client, error) {
	if cfg.YouTube.APIKey == "" {
		logger.Info("YouTube module disabled (No API Key provided)")
		return nil, nil
	}

	if cfg.YouTube.ChannelID == "" {
		logger.Warn("YouTube Channel ID is missing in config. Polling will fail.")
	}

	interval := cfg.YouTube.PollingInterval
	if interval <= 0 {
		interval = DefaultPollingInterval
	} else if interval < MinPollingInterval {
		interval = MinPollingInterval
	} else if interval > MaxPollingInterval {
		interval = MaxPollingInterval
	}

	ctx := context.Background()
	service, err := youtube.NewService(ctx, option.WithAPIKey(cfg.YouTube.APIKey))
	if err != nil {
		return nil, fmt.Errorf("failed to create YouTube service: %w", err)
	}

	// Rate Limiter: Allow 1 request every second, with a burst of 2.
	// This protects against loop malfunctions.
	limiter := rate.NewLimiter(rate.Every(1*time.Second), 2)

	return &Client{
		config:          cfg,
		service:         service,
		apiKey:          cfg.YouTube.APIKey,
		channelID:       cfg.YouTube.ChannelID,
		pollingInterval: time.Duration(interval) * time.Second,
		hub:             hub,
		db:              db,
		commands:        commands,
		lastUsage:       make(map[string]time.Time),
		cooldown:        5 * time.Second,
		logger:          logger,
		limiter:         limiter,
		stopChan:        make(chan struct{}),
	}, nil
}

func (c *Client) Start() {
	if c == nil {
		return
	}

	go func() {
		c.logger.Info("Starting YouTube module initialization...")

		if err := c.ensureLiveChatID(); err != nil {
			c.logger.Info("No active YouTube live stream at startup; entering re-init monitor loop.", zap.Error(err))
			c.reinitLoop()
			return
		}

		c.logger.Info("YouTube Live Chat ID initialized. Starting Polling Engine.")
		c.startPolling()
	}()
}

// stopContext returns a context cancelled automatically when Stop() closes stopChan.
func (c *Client) stopContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if c.stopChan == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-c.stopChan:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func (c *Client) ensureLiveChatID() error {
	// Rate Limit Check
	ctx, cancel := c.stopContext(15 * time.Second)
	defer cancel()
	if err := c.limiter.Wait(ctx); err != nil {
		return err
	}

	videoID, err := c.fetchActiveVideoID()
	if err != nil {
		return err
	}
	c.logger.Info("Found active live stream", zap.String("videoID", videoID))

	// Rate Limit Check before next call
	ctx2, cancel2 := c.stopContext(15 * time.Second)
	defer cancel2()
	if err := c.limiter.Wait(ctx2); err != nil {
		return err
	}

	liveChatID, err := c.fetchLiveChatID(videoID)
	if err != nil {
		return err
	}
	c.logger.Info("Found LiveChatID", zap.String("liveChatID", liveChatID))

	state := &database.YouTubeState{
		ChannelID:  c.channelID,
		LiveChatID: sql.NullString{String: liveChatID, Valid: true},
		UpdatedAt:  time.Now(),
	}

	if err := c.db.UpsertYouTubeState(state); err != nil {
		return fmt.Errorf("failed to save state to DB: %w", err)
	}

	if c.announcer != nil {
		c.announcer.NotifyLive(
			announcer.PlatformYouTube,
			c.lastVideoTitle,
			"https://youtube.com/watch?v="+videoID,
			videoID,
		)
	}

	return nil
}

func (c *Client) fetchLiveChatID(videoID string) (string, error) {
	ctx, cancel := c.stopContext(15 * time.Second)
	defer cancel()
	videoCall := c.service.Videos.List([]string{"liveStreamingDetails", "snippet"}).Id(videoID).Context(ctx)
	videoResponse, err := videoCall.Do()
	if err != nil {
		return "", fmt.Errorf("videos API failed: %w", err)
	}

	if len(videoResponse.Items) == 0 {
		return "", fmt.Errorf("video details not found for ID %s", videoID)
	}

	if snip := videoResponse.Items[0].Snippet; snip != nil {
		c.lastVideoTitle = snip.Title
	}

	details := videoResponse.Items[0].LiveStreamingDetails
	if details == nil || details.ActiveLiveChatId == "" {
		return "", fmt.Errorf("live stream exists but has no active chat")
	}

	return details.ActiveLiveChatId, nil
}

// confirmStreamEnded re-checks whether the channel still has an active live
// stream. Returns true only when the API confirms no active broadcast (sentinel
// ErrNoActiveStream), so a transient chat-poll error does not false-positive an
// end announce.
func (c *Client) confirmStreamEnded() bool {
	ctx, cancel := c.stopContext(15 * time.Second)
	defer cancel()
	if err := c.limiter.Wait(ctx); err != nil {
		return false
	}
	_, err := c.fetchActiveVideoID()
	return errors.Is(err, ErrNoActiveStream)
}

func (c *Client) fetchActiveVideoID() (string, error) {
	ctx, cancel := c.stopContext(15 * time.Second)
	defer cancel()
	call := c.service.Search.List([]string{"id"}).
		ChannelId(c.channelID).
		EventType("live").
		Type("video").
		MaxResults(1).
		Context(ctx)

	response, err := call.Do()
	if err != nil {
		return "", fmt.Errorf("search API failed: %w", err)
	}

	if len(response.Items) == 0 {
		return "", fmt.Errorf("channel %s: %w", c.channelID, ErrNoActiveStream)
	}

	return response.Items[0].Id.VideoId, nil
}

func (c *Client) startPolling() {
	ticker := time.NewTicker(c.pollingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stopChan:
			c.logger.Info("Stopping YouTube polling")
			return
		case <-ticker.C:
			if err := c.pollChat(); err != nil {
				c.logger.Error("YouTube polling cycle failed", zap.Error(err))
				if c.confirmStreamEnded() {
					c.logger.Info("YouTube live stream ended; announcing and re-arming")
					if c.announcer != nil {
						c.announcer.NotifyEnd(announcer.PlatformYouTube)
					}
					// Invalidate DB state so a later go-live re-arms cleanly.
					c.db.UpsertYouTubeState(&database.YouTubeState{
						ChannelID:  c.channelID,
						LiveChatID: sql.NullString{Valid: false},
						UpdatedAt:  time.Now(),
					})
					// Auto-reinit: wait for the next live without a process restart.
					go c.reinitLoop()
					return
				}
			}
		}
	}
}

// reinitLoop waits (respecting stopChan) until a new live stream is detected,
// then restarts polling. This lets YouTube re-announce a subsequent go-live in
// the same process lifetime.
func (c *Client) reinitLoop() {
	// Re-detection cadence: Search.List costs 100 YouTube API quota units/call,
	// so keep offline polling at >= reinitMinInterval to avoid exhausting daily quota.
	interval := c.pollingInterval
	if interval < reinitMinInterval {
		interval = reinitMinInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stopChan:
			c.logger.Info("Stopping YouTube re-init loop")
			return
		case <-ticker.C:
			if err := c.ensureLiveChatID(); err != nil {
				// Not live yet (or transient); keep waiting quietly.
				continue
			}
			c.logger.Info("YouTube live re-detected. Resuming polling engine.")
			go c.startPolling()
			return
		}
	}
}

func (c *Client) Stop() {
	if c == nil || c.stopChan == nil {
		return
	}
	c.stopOnce.Do(func() {
		close(c.stopChan)
	})
}

func (c *Client) pollChat() error {
	// Rate Limit Check
	ctx, cancel := c.stopContext(15 * time.Second)
	defer cancel()
	if err := c.limiter.Wait(ctx); err != nil {
		return fmt.Errorf("rate limiter error: %w", err)
	}

	state, err := c.db.GetYouTubeState(c.channelID)
	if err != nil {
		return fmt.Errorf("failed to get state: %w", err)
	}

	if !state.LiveChatID.Valid {
		return fmt.Errorf("live_chat_id is missing in DB")
	}
	liveChatID := state.LiveChatID.String

	call := c.service.LiveChatMessages.List(liveChatID, []string{"snippet", "authorDetails"}).MaxResults(200).Context(ctx)

	if state.NextPageToken.Valid && state.NextPageToken.String != "" {
		call.PageToken(state.NextPageToken.String)
	}

	response, err := call.Do()
	if err != nil {
		return fmt.Errorf("API call failed: %w", err)
	}

	c.updateState(state, response)

	if len(response.Items) > 0 {
		c.processMessages(response.Items)
	}

	return nil
}

func (c *Client) updateState(state *database.YouTubeState, response *youtube.LiveChatMessageListResponse) {
	newState := &database.YouTubeState{
		ChannelID:     c.channelID,
		LiveChatID:    state.LiveChatID,
		NextPageToken: sql.NullString{String: response.NextPageToken, Valid: true},
		UpdatedAt:     time.Now(),
	}
	if err := c.db.UpsertYouTubeState(newState); err != nil {
		c.logger.Warn("Failed to save NextPageToken", zap.Error(err))
	}
}

func (c *Client) processMessages(items []*youtube.LiveChatMessage) {
	for _, item := range items {
		if item == nil {
			continue
		}
		author := item.AuthorDetails
		authorName := ""
		if author != nil {
			authorName = author.DisplayName
		}
		if c.presence != nil && author != nil {
			c.presence.Touch(author.DisplayName)
		}
		snippet := item.Snippet
		if snippet == nil {
			continue
		}

		// Handle Super Chats
		if snippet.SuperChatDetails != nil {
			payload := map[string]interface{}{
				"type":          "youtube_super_chat",
				"user_name":     authorName,
				"amount_string": snippet.SuperChatDetails.AmountDisplayString,
				"message":       snippet.SuperChatDetails.UserComment,
				"tier":          snippet.SuperChatDetails.Tier,
			}
			c.broadcast(payload)
			c.logger.Info("Super Chat detected",
				zap.String("user", authorName),
				zap.String("amount", snippet.SuperChatDetails.AmountDisplayString),
			)
			continue
		}

		// Handle Super Stickers
		if snippet.SuperStickerDetails != nil {
			stickerAlt := ""
			if snippet.SuperStickerDetails.SuperStickerMetadata != nil {
				stickerAlt = snippet.SuperStickerDetails.SuperStickerMetadata.AltText
			}
			payload := map[string]interface{}{
				"type":          "youtube_super_sticker",
				"user_name":     authorName,
				"amount_string": snippet.SuperStickerDetails.AmountDisplayString,
				"sticker_alt":   stickerAlt,
			}
			c.broadcast(payload)
			c.logger.Info("Super Sticker detected", zap.String("user", authorName))
			continue
		}

		// Handle Text Commands
		if snippet.DisplayMessage != "" && strings.HasPrefix(snippet.DisplayMessage, "!") && author != nil {
			c.handleCommand(snippet.DisplayMessage, author)
		}
	}
}

func (c *Client) handleCommand(message string, author *youtube.LiveChatMessageAuthorDetails) {
	commandName, _, _ := strings.Cut(message[1:], " ")
	commandName = strings.ToLower(commandName)

	c.cmdMu.RLock()
	cmdData, exists := c.commands[commandName]
	c.cmdMu.RUnlock()
	if !exists {
		return
	}

	hasPerm := false
	switch cmdData.Permission {
	case twitch.PermissionEveryone:
		hasPerm = true
	case twitch.PermissionVIP:
		hasPerm = author.IsChatModerator || author.IsChatOwner
	case twitch.PermissionSubscriber:
		hasPerm = author.IsChatSponsor || author.IsChatModerator || author.IsChatOwner
	case twitch.PermissionOwner:
		hasPerm = author.IsChatOwner
	}

	if !hasPerm {
		return
	}

	if cmdData.IsBroadcasterOnly && !author.IsChatOwner {
		c.logger.Warn("Unauthorized access attempt to owner command", zap.String("command", commandName), zap.String("user", author.DisplayName))
		return
	}

	// Enforce per-command cooldown when configured to prevent FFmpeg process flooding
	if c.cooldown > 0 {
		c.cmdMu.Lock()
		if c.lastUsage == nil {
			c.lastUsage = make(map[string]time.Time)
		}
		if last, ok := c.lastUsage[commandName]; ok && time.Since(last) < c.cooldown {
			c.cmdMu.Unlock()
			c.logger.Info("YouTube command on cooldown", zap.String("command", commandName), zap.String("user", author.DisplayName))
			return
		}
		c.lastUsage[commandName] = time.Now()
		c.cmdMu.Unlock()
	}

	c.logger.Info("YouTube Command Triggered", zap.String("command", commandName), zap.String("user", author.DisplayName))

	if cmdData.MediaType == "multi_action" {
		twitch.ExecuteMultiActions(cmdData.Actions, commandName, author.IsChatOwner, func(v any) { _ = c.hub.BroadcastJSON(v) }, c.logger)
		return
	}

	payload := twitch.ChatAlertPayload{
		Type:           "sound_command",
		Filename:       cmdData.Filename,
		MediaType:      cmdData.MediaType,
		Command:        "!" + commandName,
		IsBroadcaster:  author.IsChatOwner,
		IsOwnerCommand: cmdData.IsBroadcasterOnly,
	}


	htmlEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Chat.HTML)
	streamingEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Chat.Streaming)
	discordEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Chat.Discord)

	if htmlEnabled {
		c.hub.BroadcastJSON(payload)
	}

	if streamingEnabled || discordEnabled {
		fullPath := filepath.Join(c.config.ChatBridgeDIR, "static", "chat", cmdData.Filename)
		go audio.PlayAlert("chat_command_"+commandName, fullPath, streamingEnabled, discordEnabled, c.config.Overlay.Chat.Volume)
	}
}

func (c *Client) broadcast(payload map[string]interface{}) {

	htmlEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Alerts.HTML)
	streamingEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Alerts.Streaming)
	discordEnabled := bool(c.config.Overlay.Enable) && bool(c.config.Overlay.Alerts.Discord)

	if htmlEnabled {
		c.hub.BroadcastJSON(payload)
	}

	if streamingEnabled || discordEnabled {
		fullPath := filepath.Join(c.config.ChatBridgeDIR, "static", "alerts", "alert.mp3")
		go audio.PlayAlert("youtube_alert", fullPath, streamingEnabled, discordEnabled, c.config.Overlay.Alerts.Volume)
	}
}

// SetPresence attaches a shared presence tracker so YouTube chat activity is
// counted as live-watching by features like the lottery.
func (c *Client) SetPresence(p *twitch.PresenceTracker) {
	if c == nil {
		return
	}
	c.presence = p
}
