package database

import (
	"database/sql"
	"testing"
	"time"

	"VLX_ChatBridge/internal/core/config"

	_ "github.com/mattn/go-sqlite3"
	"go.uber.org/zap"
)

func setupInMemoryDB(t *testing.T) *DB {
	t.Helper()
	sqlDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("failed to open in-memory sqlite: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	schemas := []string{
		`CREATE TABLE twitch_credentials (
			user_id TEXT PRIMARY KEY,
			access_token TEXT NOT NULL,
			refresh_token TEXT NOT NULL,
			expires_at DATETIME NOT NULL
		);`,
		`CREATE TABLE twitch_subscriptions (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			event_type TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at DATETIME NOT NULL
		);`,
		`CREATE TABLE youtube_state (
			channel_id TEXT PRIMARY KEY,
			live_chat_id TEXT,
			next_page_token TEXT,
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE announce_log (
			platform TEXT NOT NULL,
			stream_id TEXT NOT NULL,
			announced_at DATETIME NOT NULL,
			PRIMARY KEY (platform, stream_id)
		);`,
	}
	for _, s := range schemas {
		if _, err := sqlDB.Exec(s); err != nil {
			t.Fatalf("failed to create table: %v", err)
		}
	}

	logger, _ := zap.NewDevelopment()
	return &DB{
		sql:    sqlDB,
		logger: logger,
	}
}

func TestGetAndUpsertYouTubeState(t *testing.T) {
	testDB := setupInMemoryDB(t)
	channelID := "test_channel"
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("no rows error", func(t *testing.T) {
		state, err := testDB.GetYouTubeState(channelID)
		if err != sql.ErrNoRows {
			t.Errorf("expected error %v, got %v", sql.ErrNoRows, err)
		}
		if state.ChannelID != channelID {
			t.Errorf("expected ChannelID %s, got %s", channelID, state.ChannelID)
		}
	})

	t.Run("successful upsert and retrieval", func(t *testing.T) {
		in := &YouTubeState{
			ChannelID:     channelID,
			LiveChatID:    sql.NullString{String: "chat_123", Valid: true},
			NextPageToken: sql.NullString{String: "token_456", Valid: true},
			UpdatedAt:     now,
		}
		if err := testDB.UpsertYouTubeState(in); err != nil {
			t.Fatalf("UpsertYouTubeState failed: %v", err)
		}

		state, err := testDB.GetYouTubeState(channelID)
		if err != nil {
			t.Fatalf("GetYouTubeState failed: %v", err)
		}
		if state.ChannelID != channelID {
			t.Errorf("expected ChannelID %s, got %s", channelID, state.ChannelID)
		}
		if state.LiveChatID.String != "chat_123" {
			t.Errorf("expected LiveChatID chat_123, got %s", state.LiveChatID.String)
		}
		if state.NextPageToken.String != "token_456" {
			t.Errorf("expected NextPageToken token_456, got %s", state.NextPageToken.String)
		}
	})
}

func TestNewConnection(t *testing.T) {
	oldDriver := dbDriverName
	defer func() { dbDriverName = oldDriver }()

	t.Run("successful connection", func(t *testing.T) {
		dbDriverName = "sqlite3"
		logger, _ := zap.NewDevelopment()
		conn, err := NewConnection(config.DatabaseConfig{Path: ":memory:"}, logger)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if conn == nil {
			t.Fatal("expected connection, got nil")
		}
		conn.Close()
	})

	t.Run("open failure", func(t *testing.T) {
		dbDriverName = "invalid_driver_test_coverage_fix"
		logger, _ := zap.NewDevelopment()
		conn, err := NewConnection(config.DatabaseConfig{Path: ":memory:"}, logger)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if conn != nil {
			t.Fatal("expected nil connection, got conn")
		}
	})
}

func TestGetEnabledSubscriptionsByUsers(t *testing.T) {
	testDB := setupInMemoryDB(t)

	t.Run("empty user ids", func(t *testing.T) {
		result, err := testDB.GetEnabledSubscriptionsByUsers([]string{})
		if err != nil {
			t.Errorf("unexpected error: %s", err)
		}
		if len(result) != 0 {
			t.Errorf("expected empty result, got %v", result)
		}
	})

	t.Run("successful retrieval", func(t *testing.T) {
		subs := []*TwitchSubscription{
			{ID: "s1", UserID: "user1", EventType: "channel.follow", Status: "enabled", CreatedAt: time.Now()},
			{ID: "s2", UserID: "user1", EventType: "channel.subscribe", Status: "enabled", CreatedAt: time.Now()},
			{ID: "s3", UserID: "user2", EventType: "channel.cheer", Status: "enabled", CreatedAt: time.Now()},
		}
		for _, s := range subs {
			if err := testDB.CreateSubscription(s); err != nil {
				t.Fatalf("CreateSubscription failed: %v", err)
			}
		}

		result, err := testDB.GetEnabledSubscriptionsByUsers([]string{"user1", "user2"})
		if err != nil {
			t.Fatalf("GetEnabledSubscriptionsByUsers failed: %v", err)
		}
		if len(result) != 2 {
			t.Errorf("expected 2 users in result, got %d", len(result))
		}
		if !result["user1"]["channel.follow"] || !result["user1"]["channel.subscribe"] || !result["user2"]["channel.cheer"] {
			t.Errorf("unexpected subscriptions map: %+v", result)
		}
	})
}

func TestTwitchCredentialsLifecycle(t *testing.T) {
	testDB := setupInMemoryDB(t)
	userID := "user123"
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("no rows error", func(t *testing.T) {
		creds, err := testDB.GetTwitchCredentials(userID)
		if err != sql.ErrNoRows {
			t.Errorf("expected error %v, got %v", sql.ErrNoRows, err)
		}
		if creds.UserID != userID {
			t.Errorf("expected UserID %s, got %s", userID, creds.UserID)
		}
	})

	t.Run("successful upsert and retrieval", func(t *testing.T) {
		in := &TwitchCredentials{
			UserID:       userID,
			AccessToken:  "access123",
			RefreshToken: "refresh456",
			ExpiresAt:    now,
		}
		if err := testDB.UpsertTwitchCredentials(in); err != nil {
			t.Fatalf("UpsertTwitchCredentials failed: %v", err)
		}

		creds, err := testDB.GetTwitchCredentials(userID)
		if err != nil {
			t.Fatalf("GetTwitchCredentials failed: %v", err)
		}
		if creds.AccessToken != "access123" || creds.RefreshToken != "refresh456" {
			t.Errorf("unexpected credentials: %+v", creds)
		}
	})
}
