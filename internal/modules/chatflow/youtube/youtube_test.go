package youtube

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/modules/chatflow/twitch"
	"VLX_ChatBridge/internal/modules/chatflow/websocket"

	"go.uber.org/zap"
	"google.golang.org/api/youtube/v3"
)

func TestProcessMessages(t *testing.T) {
	// 1. Setup Hub to capture broadcasts
	os.WriteFile("test.mp3", []byte("dummy"), 0644)
	defer os.Remove("test.mp3")
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)

	// Create a dummy command map
	commands := twitch.AudioCommandsMap{
		"test": {Filename: "test.mp3", Permission: twitch.PermissionEveryone, MediaType: "audio"},
	}

	cfg := &config.Config{
		Overlay: config.OverlayConfig{
			Enable: true,
			Chat: config.OverlayTargetConfig{HTML: true},
			Alerts: config.OverlayTargetConfig{HTML: true},
		},
	}

	client := &Client{
		config:   cfg,
		hub:      hub,
		commands: commands,
		logger:   logger,
	}

	// 2. Prepare mock messages
	messages := []*youtube.LiveChatMessage{
		{
			Snippet: &youtube.LiveChatMessageSnippet{
				DisplayMessage:   "!test",
				SuperChatDetails: nil,
			},
			AuthorDetails: &youtube.LiveChatMessageAuthorDetails{
				DisplayName: "User1",
			},
		},
		{
			Snippet: &youtube.LiveChatMessageSnippet{
				SuperChatDetails: &youtube.LiveChatSuperChatDetails{
					AmountDisplayString: "$5.00",
					UserComment:         "Great stream!",
					Tier:                1,
				},
			},
			AuthorDetails: &youtube.LiveChatMessageAuthorDetails{
				DisplayName: "Donator1",
			},
		},
	}

	// 3. Run processing in a goroutine to not block reading from channel
	go func() {
		client.processMessages(messages)
	}()

	// 4. Assertions (Read from Hub.Broadcast)
	timeout := time.After(1 * time.Second)
	receivedCount := 0

	for i := 0; i < 2; i++ {
		select {
		case msg := <-hub.Broadcast:
			var payload map[string]interface{}
			if err := json.Unmarshal(msg, &payload); err != nil {
				t.Fatalf("Failed to unmarshal JSON: %v", err)
			}

			msgType := payload["type"].(string)
			if msgType == "sound_command" {
				if payload["filename"] != "test.mp3" {
					t.Errorf("Expected filename test.mp3, got %v", payload["filename"])
				}
			} else if msgType == "youtube_super_chat" {
				if payload["amount_string"] != "$5.00" {
					t.Errorf("Expected amount $5.00, got %v", payload["amount_string"])
				}
			} else {
				t.Errorf("Unexpected message type: %s", msgType)
			}
			receivedCount++
		case <-timeout:
			t.Fatal("Timeout waiting for broadcasts")
		}
	}

	if receivedCount != 2 {
		t.Errorf("Expected 2 broadcasts, got %d", receivedCount)
	}
}

func TestHandleCommand(t *testing.T) {
	os.WriteFile("test.mp3", []byte("dummy"), 0644)
	defer os.Remove("test.mp3")
	os.WriteFile("vip.mp3", []byte("dummy"), 0644)
	defer os.Remove("vip.mp3")
	os.WriteFile("sub.mp3", []byte("dummy"), 0644)
	defer os.Remove("sub.mp3")
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)

	commands := twitch.AudioCommandsMap{
		"test":   {Filename: "test.mp3", Permission: twitch.PermissionEveryone, MediaType: "audio"},
		"vipcmd": {Filename: "vip.mp3", Permission: twitch.PermissionVIP, MediaType: "audio"},
		"subcmd": {Filename: "sub.mp3", Permission: twitch.PermissionSubscriber, MediaType: "audio"},
	}

	cfg := &config.Config{
		Overlay: config.OverlayConfig{
			Enable: true,
			Chat: config.OverlayTargetConfig{HTML: true},
		},
	}

	client := &Client{
		config:   cfg,
		commands: commands,
		logger:   logger,
		hub:      hub,
	}

	tests := []struct {
		name          string
		message       string
		author        *youtube.LiveChatMessageAuthorDetails
		expectTrigger bool
		expectedFile  string
	}{
		{
			name:          "Everyone command - normal user",
			message:       "!test",
			author:        &youtube.LiveChatMessageAuthorDetails{},
			expectTrigger: true,
			expectedFile:  "test.mp3",
		},
		{
			name:          "Everyone command - with args",
			message:       "!test arg1 arg2",
			author:        &youtube.LiveChatMessageAuthorDetails{},
			expectTrigger: true,
			expectedFile:  "test.mp3",
		},
		{
			name:          "Case insensitive command",
			message:       "!TEST",
			author:        &youtube.LiveChatMessageAuthorDetails{},
			expectTrigger: true,
			expectedFile:  "test.mp3",
		},
		{
			name:          "Unknown command",
			message:       "!unknown",
			author:        &youtube.LiveChatMessageAuthorDetails{},
			expectTrigger: false,
		},
		{
			name:          "VIP command - normal user",
			message:       "!vipcmd",
			author:        &youtube.LiveChatMessageAuthorDetails{},
			expectTrigger: false,
		},
		{
			name:          "VIP command - moderator",
			message:       "!vipcmd",
			author:        &youtube.LiveChatMessageAuthorDetails{IsChatModerator: true},
			expectTrigger: true,
			expectedFile:  "vip.mp3",
		},
		{
			name:          "VIP command - owner",
			message:       "!vipcmd",
			author:        &youtube.LiveChatMessageAuthorDetails{IsChatOwner: true},
			expectTrigger: true,
			expectedFile:  "vip.mp3",
		},
		{
			name:          "Sub command - normal user",
			message:       "!subcmd",
			author:        &youtube.LiveChatMessageAuthorDetails{},
			expectTrigger: false,
		},
		{
			name:          "Sub command - sponsor",
			message:       "!subcmd",
			author:        &youtube.LiveChatMessageAuthorDetails{IsChatSponsor: true},
			expectTrigger: true,
			expectedFile:  "sub.mp3",
		},
		{
			name:          "Sub command - moderator",
			message:       "!subcmd",
			author:        &youtube.LiveChatMessageAuthorDetails{IsChatModerator: true},
			expectTrigger: true,
			expectedFile:  "sub.mp3",
		},
		{
			name:          "Sub command - owner",
			message:       "!subcmd",
			author:        &youtube.LiveChatMessageAuthorDetails{IsChatOwner: true},
			expectTrigger: true,
			expectedFile:  "sub.mp3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := websocket.NewHub(logger)
			// Replace unbuffered channel with buffered channel to prevent blocking
			hub.Broadcast = make(chan []byte, 1)
			client.hub = hub

			client.handleCommand(tt.message, tt.author)

			if tt.expectTrigger {
				select {
				case msg := <-hub.Broadcast:
					var payload map[string]interface{}
					if err := json.Unmarshal(msg, &payload); err != nil {
						t.Fatalf("Failed to unmarshal JSON: %v", err)
					}
					if payload["filename"] != tt.expectedFile {
						t.Errorf("Expected filename %s, got %v", tt.expectedFile, payload["filename"])
					}
					if payload["type"] != "sound_command" {
						t.Errorf("Expected type sound_command, got %v", payload["type"])
					}
				default:
					t.Errorf("Expected broadcast but got none")
				}
			} else {
				select {
				case <-hub.Broadcast:
					t.Errorf("Expected no broadcast, but received one")
				default:
					// Passed
				}
			}
		})
	}
}

func TestStop_Idempotent(t *testing.T) {
	c := &Client{stopChan: make(chan struct{})}
	c.Stop()
	// Second Stop must not panic with close of closed channel
	c.Stop()
}

func TestProcessMessages_NilSafe(t *testing.T) {
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)
	hub.Broadcast = make(chan []byte, 4)
	defer hub.Stop()

	cfg := &config.Config{
		Overlay: config.OverlayConfig{
			Enable: true,
			Alerts: config.OverlayTargetConfig{HTML: true},
		},
	}
	c := &Client{config: cfg, hub: hub, logger: logger}

	// None of these malformed/partial items should panic
	items := []*youtube.LiveChatMessage{
		nil,
		{Snippet: nil, AuthorDetails: nil},
		{Snippet: &youtube.LiveChatMessageSnippet{DisplayMessage: "!test"}, AuthorDetails: nil},
		{
			Snippet: &youtube.LiveChatMessageSnippet{
				SuperChatDetails: &youtube.LiveChatSuperChatDetails{AmountDisplayString: "$1.00"},
			},
			AuthorDetails: nil,
		},
		{
			Snippet: &youtube.LiveChatMessageSnippet{
				SuperStickerDetails: &youtube.LiveChatSuperStickerDetails{
					AmountDisplayString:  "$2.00",
					SuperStickerMetadata: nil,
				},
			},
			AuthorDetails: nil,
		},
	}
	c.processMessages(items)
	if len(hub.Broadcast) != 2 {
		t.Fatalf("expected 2 safe broadcasts (superchat + supersticker), got %d", len(hub.Broadcast))
	}
}

func TestHandleCommand_OwnerAndCooldown(t *testing.T) {
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)
	hub.Broadcast = make(chan []byte, 4)

	cfg := &config.Config{}
	cfg.Overlay.Enable = true
	cfg.Overlay.Chat.HTML = true

	client := &Client{
		config:   cfg,
		hub:      hub,
		logger:   logger,
		cooldown: 5 * time.Second,
		commands: twitch.AudioCommandsMap{
			"secret": {
				Filename:          "owner/secret.mp3",
				MediaType:         "audio",
				Permission:        twitch.PermissionOwner,
				IsBroadcasterOnly: true,
			},
		},
	}

	// Non-owner must be blocked
	client.handleCommand("!secret", &youtube.LiveChatMessageAuthorDetails{IsChatModerator: true})
	select {
	case msg := <-hub.Broadcast:
		t.Fatalf("expected non-owner to be blocked, got %s", string(msg))
	default:
	}

	// Channel owner succeeds and sets IsOwnerCommand=true
	client.handleCommand("!secret", &youtube.LiveChatMessageAuthorDetails{IsChatOwner: true})
	select {
	case msg := <-hub.Broadcast:
		var payload map[string]interface{}
		if err := json.Unmarshal(msg, &payload); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if payload["is_owner_command"] != true {
			t.Errorf("expected is_owner_command=true, got %v", payload["is_owner_command"])
		}
	default:
		t.Fatal("expected owner command broadcast")
	}

	// Immediate second invocation hits cooldown
	client.handleCommand("!secret", &youtube.LiveChatMessageAuthorDetails{IsChatOwner: true})
	select {
	case msg := <-hub.Broadcast:
		t.Fatalf("expected second rapid call to be blocked by cooldown, got %s", string(msg))
	default:
	}
}
