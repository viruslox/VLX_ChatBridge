package twitch

import (
	"bytes"
	"database/sql"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/modules/chatflow/database"
	"VLX_ChatBridge/internal/modules/chatflow/websocket"

	_ "github.com/mattn/go-sqlite3"
	"go.uber.org/zap"
)

// mockTransport intercepts HTTP requests and returns predefined responses
type mockTransport struct {
	roundTripFunc func(req *http.Request) *http.Response
}

func (m *mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return m.roundTripFunc(req), nil
}

// setupTestDB creates an in-memory sqlite database connection
func setupTestDB(t *testing.T) *database.DB {
	t.Helper()
	sqlDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("Failed to create in-memory DB: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	_, err = sqlDB.Exec(`
		CREATE TABLE twitch_credentials (
			user_id TEXT PRIMARY KEY,
			access_token TEXT NOT NULL,
			refresh_token TEXT NOT NULL,
			expires_at DATETIME NOT NULL
		);
		CREATE TABLE twitch_subscriptions (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			event_type TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at DATETIME NOT NULL
		);
	`)
	if err != nil {
		t.Fatalf("Failed to init schema: %v", err)
	}

	logger := zap.NewNop()
	return database.ExportedForTesting(sqlDB, logger)
}

func TestNewClient_Success(t *testing.T) {
	db := setupTestDB(t)
	if err := db.UpsertTwitchCredentials(&database.TwitchCredentials{
		UserID:       "mock_user_id",
		AccessToken:  "db_token",
		RefreshToken: "db_refresh",
		ExpiresAt:    time.Now().Add(1 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	http.DefaultClient.Transport = &mockTransport{
		roundTripFunc: func(req *http.Request) *http.Response {
			urlStr := req.URL.String()
			if strings.Contains(urlStr, "oauth2/token") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"access_token": "app_token", "expires_in": 3600}`)),
					Header:     make(http.Header),
				}
			}
			if strings.Contains(urlStr, "helix/users") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"data": [{"id": "mock_user_id", "login": "test_channel"}]}`)),
					Header:     make(http.Header),
				}
			}
			t.Fatalf("Unexpected request: %s", urlStr)
			return nil
		},
	}
	defer func() { http.DefaultClient.Transport = nil }()

	cfg := config.TwitchConfig{
		ClientID:     "mock_client_id",
		ClientSecret: "mock_client_secret",
	}
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)
	go hub.Run()

	client, err := NewClient(&config.Config{Twitch: cfg}, []string{"test_channel"}, "http://localhost", hub, db, logger)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	if client == nil {
		t.Fatal("Expected client, got nil")
	}
}

func TestNewClient_AppTokenFailure(t *testing.T) {
	db := setupTestDB(t)

	http.DefaultClient.Transport = &mockTransport{
		roundTripFunc: func(req *http.Request) *http.Response {
			if strings.Contains(req.URL.String(), "oauth2/token") {
				return &http.Response{
					StatusCode: 401,
					Body:       io.NopCloser(bytes.NewBufferString(`{"error": "unauthorized", "message": "Invalid client secret"}`)),
					Header:     make(http.Header),
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(`{}`)), Header: make(http.Header)}
		},
	}
	defer func() { http.DefaultClient.Transport = nil }()

	cfg := config.TwitchConfig{ClientID: "mock", ClientSecret: "mock"}
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)

	client, err := NewClient(&config.Config{Twitch: cfg}, []string{"test_channel"}, "http://localhost", hub, db, logger)
	if err == nil {
		t.Fatal("Expected error due to app token failure, got nil")
	}
	if client != nil {
		t.Fatal("Expected nil client, got a client instance")
	}
	if !strings.Contains(err.Error(), "failed to generate app access token") {
		t.Errorf("Expected error about app access token, got: %v", err)
	}
}

func TestNewClient_EmptyChannels(t *testing.T) {
	db := setupTestDB(t)

	http.DefaultClient.Transport = &mockTransport{
		roundTripFunc: func(req *http.Request) *http.Response {
			if strings.Contains(req.URL.String(), "oauth2/token") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"access_token": "app_token"}`)),
					Header:     make(http.Header),
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(`{}`)), Header: make(http.Header)}
		},
	}
	defer func() { http.DefaultClient.Transport = nil }()

	cfg := config.TwitchConfig{ClientID: "mock", ClientSecret: "mock"}
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)

	client, err := NewClient(&config.Config{Twitch: cfg}, []string{}, "http://localhost", hub, db, logger)
	if err == nil {
		t.Fatal("Expected error due to empty monitoring channels, got nil")
	}
	if client != nil {
		t.Fatal("Expected nil client")
	}
	if !strings.Contains(err.Error(), "monitoring channels list is empty") {
		t.Errorf("Expected specific error, got: %v", err)
	}
}

func TestNewClient_FallbackToken(t *testing.T) {
	db := setupTestDB(t)

	http.DefaultClient.Transport = &mockTransport{
		roundTripFunc: func(req *http.Request) *http.Response {
			urlStr := req.URL.String()
			if strings.Contains(urlStr, "oauth2/token") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"access_token": "app_token"}`)),
					Header:     make(http.Header),
				}
			}
			if strings.Contains(urlStr, "helix/users") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"data": [{"id": "mock_user_id", "login": "test_channel"}]}`)),
					Header:     make(http.Header),
				}
			}
			if strings.Contains(urlStr, "oauth2/validate") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"client_id": "mock_client", "login": "test_channel", "user_id": "mock_user_id"}`)),
					Header:     make(http.Header),
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(`{}`)), Header: make(http.Header)}
		},
	}
	defer func() { http.DefaultClient.Transport = nil }()

	cfg := config.TwitchConfig{
		ClientID:     "mock",
		ClientSecret: "mock",
	}
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)
	go hub.Run()

	client, err := NewClient(&config.Config{Twitch: cfg}, []string{"test_channel"}, "http://localhost", hub, db, logger)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	if client == nil {
		t.Fatal("Expected client, got nil")
	}
}

func TestNewClient_InvalidToken(t *testing.T) {
	db := setupTestDB(t)

	http.DefaultClient.Transport = &mockTransport{
		roundTripFunc: func(req *http.Request) *http.Response {
			urlStr := req.URL.String()
			if strings.Contains(urlStr, "oauth2/token") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"access_token": "app_token"}`)),
					Header:     make(http.Header),
				}
			}
			if strings.Contains(urlStr, "helix/users") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"data": [{"id": "mock_user_id", "login": "test_channel"}]}`)),
					Header:     make(http.Header),
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(`{}`)), Header: make(http.Header)}
		},
	}
	defer func() { http.DefaultClient.Transport = nil }()

	cfg := config.TwitchConfig{ClientID: "mock", ClientSecret: "mock"}
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)
	go hub.Run()

	client, err := NewClient(&config.Config{Twitch: cfg}, []string{"test_channel"}, "http://localhost", hub, db, logger)
	if err != nil {
		t.Fatalf("Expected no error (it logs a warning), got %v", err)
	}
	if client == nil {
		t.Fatal("Expected client, got nil")
	}
}

func TestNewClient_UserResolveFailure(t *testing.T) {
	db := setupTestDB(t)

	http.DefaultClient.Transport = &mockTransport{
		roundTripFunc: func(req *http.Request) *http.Response {
			urlStr := req.URL.String()
			if strings.Contains(urlStr, "oauth2/token") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"access_token": "app_token"}`)),
					Header:     make(http.Header),
				}
			}
			if strings.Contains(urlStr, "helix/users") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"data": []}`)),
					Header:     make(http.Header),
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(`{}`)), Header: make(http.Header)}
		},
	}
	defer func() { http.DefaultClient.Transport = nil }()

	cfg := config.TwitchConfig{ClientID: "mock", ClientSecret: "mock"}
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)
	go hub.Run()

	client, err := NewClient(&config.Config{Twitch: cfg}, []string{"invalid_channel"}, "http://localhost", hub, db, logger)
	if err != nil {
		t.Fatalf("Expected no error (fails gracefully and logs), got %v", err)
	}
	if client == nil {
		t.Fatal("Expected client, got nil")
	}
}

func TestNewClient_TokenRefresh(t *testing.T) {
	db := setupTestDB(t)
	if err := db.UpsertTwitchCredentials(&database.TwitchCredentials{
		UserID:       "mock_user_id",
		AccessToken:  "expired_token",
		RefreshToken: "refresh_token_123",
		ExpiresAt:    time.Now().Add(-1 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	http.DefaultClient.Transport = &mockTransport{
		roundTripFunc: func(req *http.Request) *http.Response {
			urlStr := req.URL.String()
			if strings.Contains(urlStr, "oauth2/token") && strings.Contains(urlStr, "grant_type=client_credentials") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"access_token": "app_token"}`)),
					Header:     make(http.Header),
				}
			}
			if strings.Contains(urlStr, "helix/users") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"data": [{"id": "mock_user_id", "login": "test_channel"}]}`)),
					Header:     make(http.Header),
				}
			}
			if strings.Contains(urlStr, "oauth2/token") && strings.Contains(urlStr, "grant_type=refresh_token") {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewBufferString(`{"access_token": "new_access_token", "refresh_token": "new_refresh_token", "expires_in": 3600}`)),
					Header:     make(http.Header),
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(`{}`)), Header: make(http.Header)}
		},
	}
	defer func() { http.DefaultClient.Transport = nil }()

	cfg := config.TwitchConfig{ClientID: "mock", ClientSecret: "mock"}
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)
	go hub.Run()

	client, err := NewClient(&config.Config{Twitch: cfg}, []string{"test_channel"}, "http://localhost", hub, db, logger)
	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	if client == nil {
		t.Fatal("Expected client, got nil")
	}

	updated, err := db.GetTwitchCredentials("mock_user_id")
	if err != nil {
		t.Fatalf("failed to read updated creds: %v", err)
	}
	if updated.AccessToken != "new_access_token" || updated.RefreshToken != "new_refresh_token" {
		t.Fatalf("expected refreshed token in DB, got %+v", updated)
	}
}
