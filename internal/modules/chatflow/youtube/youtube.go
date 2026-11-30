package youtube

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/events"
	"VLX_ChatBridge/internal/modules/chatflow/announcer"
	"VLX_ChatBridge/internal/modules/chatflow/audio"
	"path/filepath"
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
	logger          *zap.Logger
	limiter         *rate.Limiter // Rate Limiter
	stopChan        chan struct{}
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
			c.logger.Error("YouTube Initialization failed. Polling halted.", zap.Error(err))
			return
		}

		c.logger.Info("YouTube Live Chat ID initialized. Starting Polling Engine.")
		c.startPolling()
	}()
}

func (c *Client) ensureLiveChatID() error {
	// Rate Limit Check
	if err := c.limiter.Wait(context.Background()); err != nil {
		return err
	}

	videoID, err := c.fetchActiveVideoID()
	if err != nil {
		return err
	}
	c.logger.Info("Found active live stream", zap.String("videoID", videoID))

	// Rate Limit Check before next call
	if err := c.limiter.Wait(context.Background()); err != nil {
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
	videoCall := c.service.Videos.List([]string{"liveStreamingDetails", "snippet"}).Id(videoID)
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
	if err := c.limiter.Wait(context.Background()); err != nil {
		return false
	}
	_, err := c.fetchActiveVideoID()
	return errors.Is(err, ErrNoActiveStream)
}

func (c *Client) fetchActiveVideoID() (string, error) {
	call := c.service.Search.List([]string{"id"}).
		ChannelId(c.channelID).
		EventType("live").
		Type("video").
		MaxResults(1)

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
	// Re-detection cadence: reuse the polling interval but never hammer the API.
	interval := c.pollingInterval
	if interval < 15*time.Second {
		interval = 15 * time.Second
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
	if c == nil {
		return
	}
	close(c.stopChan)
}

func (c *Client) pollChat() error {
	// Rate Limit Check
	if err := c.limiter.Wait(context.Background()); err != nil {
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

	call := c.service.LiveChatMessages.List(liveChatID, []string{"snippet", "authorDetails"}).MaxResults(200)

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
		author := item.AuthorDetails
		if c.presence != nil && author != nil {
			c.presence.Touch(author.DisplayName)
		}
		snippet := item.Snippet

		// Handle Super Chats
		if snippet.SuperChatDetails != nil {
			payload := map[string]interface{}{
				"type":          "youtube_super_chat",
				"user_name":     author.DisplayName,
				"amount_string": snippet.SuperChatDetails.AmountDisplayString,
				"message":       snippet.SuperChatDetails.UserComment,
				"tier":          snippet.SuperChatDetails.Tier,
			}
			c.broadcast(payload)
			c.logger.Info("Super Chat detected",
				zap.String("user", author.DisplayName),
				zap.String("amount", snippet.SuperChatDetails.AmountDisplayString),
			)
			continue
		}

		// Handle Super Stickers
		if snippet.SuperStickerDetails != nil {
			payload := map[string]interface{}{
				"type":          "youtube_super_sticker",
				"user_name":     author.DisplayName,
				"amount_string": snippet.SuperStickerDetails.AmountDisplayString,
				"sticker_alt":   snippet.SuperStickerDetails.SuperStickerMetadata.AltText,
			}
			c.broadcast(payload)
			c.logger.Info("Super Sticker detected", zap.String("user", author.DisplayName))
			continue
		}

		// Handle Text Commands
		if snippet.DisplayMessage != "" && strings.HasPrefix(snippet.DisplayMessage, "!") {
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
	}

	if !hasPerm {
		return
	}

	if cmdData.IsBroadcasterOnly && !author.IsChatOwner {
		c.logger.Warn("Unauthorized access attempt to owner command", zap.String("command", commandName), zap.String("user", author.DisplayName))
		return
	}

	c.logger.Info("YouTube Command Triggered", zap.String("command", commandName), zap.String("user", author.DisplayName))

	if cmdData.MediaType == "multi_action" {
		for _, action := range cmdData.Actions {
			transport, _ := action["transport"].(string)

			if transport == "ipc" {
				action["is_broadcaster"] = author.IsChatOwner
				action["command"] = "!" + commandName
				action["type"] = "ipc_control"

				c.hub.BroadcastJSON(action)

				outData, err := json.Marshal(action)
				if err == nil {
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

					req, err := http.NewRequest(method, url, reqBody)
					if err != nil {
						c.logger.Error("Failed to create multi_action http request", zap.String("command", commandName), zap.Error(err))
						return
					}

					if headers, ok := reqData["headers"].(map[string]interface{}); ok {
						for k, v := range headers {
							if valStr, isStr := v.(string); isStr {
								req.Header.Set(k, valStr)
							}
						}
					}
					
					req.Header.Set("Content-Type", "application/json")

					resp, err := twitch.DoWebhookRequest(req)
					if err != nil {
						c.logger.Error("Failed to execute multi_action http request", zap.String("command", commandName), zap.Error(err))
						return
					}
					defer resp.Body.Close()

					c.logger.Info("Multi-action HTTP request fired", zap.String("command", commandName), zap.String("url", url))
				}(action)
			}
		}
		return
	}

	payload := twitch.ChatAlertPayload{
		Type:          "sound_command",
		Filename:      cmdData.Filename,
		MediaType:     cmdData.MediaType,
		Command:       "!" + commandName,
		IsBroadcaster: author.IsChatOwner,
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
