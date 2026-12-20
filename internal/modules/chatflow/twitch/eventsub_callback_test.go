package twitch

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/modules/chatflow/websocket"

	"go.uber.org/zap"
)

func signEventSubRequest(req *http.Request, secret, id, ts string, body []byte) {
	req.Header.Set("Twitch-Eventsub-Message-Id", id)
	req.Header.Set("Twitch-Eventsub-Message-Timestamp", ts)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(id + ts))
	mac.Write(body)
	req.Header.Set("Twitch-Eventsub-Message-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
}

func TestHandleEventSubCallback_EmptySecretRejected(t *testing.T) {
	c := &Client{
		config: &config.Config{Twitch: config.TwitchConfig{WebhookSecret: ""}},
		logger: zap.NewNop(),
	}
	body := []byte(`{"challenge":"abc"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/twitch", bytes.NewReader(body))
	req.Header.Set("Twitch-Eventsub-Message-Type", "webhook_callback_verification")
	signEventSubRequest(req, "", "msg-1", time.Now().UTC().Format(time.RFC3339Nano), body)

	rr := httptest.NewRecorder()
	c.HandleEventSubCallback(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when webhook secret is empty, got %d", rr.Code)
	}
}

func TestHandleEventSubCallback_OversizedBodyRejected(t *testing.T) {
	c := &Client{
		config: &config.Config{Twitch: config.TwitchConfig{WebhookSecret: "topsecret"}},
		logger: zap.NewNop(),
	}
	huge := bytes.Repeat([]byte("a"), maxEventSubBodyBytes+1024)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/twitch", bytes.NewReader(huge))
	req.Header.Set("Twitch-Eventsub-Message-Type", "notification")
	signEventSubRequest(req, "topsecret", "msg-huge", time.Now().UTC().Format(time.RFC3339Nano), huge)

	rr := httptest.NewRecorder()
	c.HandleEventSubCallback(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got %d", rr.Code)
	}
}

func TestHandleEventSubCallback_ReplayTimestampRejected(t *testing.T) {
	c := &Client{
		config: &config.Config{Twitch: config.TwitchConfig{WebhookSecret: "topsecret"}},
		logger: zap.NewNop(),
	}
	body := []byte(`{"challenge":"abc"}`)

	cases := []struct {
		name string
		ts   string
	}{
		{"expired", time.Now().Add(-15 * time.Minute).UTC().Format(time.RFC3339Nano)},
		{"too far in future", time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339Nano)},
		{"malformed", "not-a-timestamp"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/webhooks/twitch", bytes.NewReader(body))
			req.Header.Set("Twitch-Eventsub-Message-Type", "webhook_callback_verification")
			signEventSubRequest(req, "topsecret", "msg-ts-"+tc.name, tc.ts, body)

			rr := httptest.NewRecorder()
			c.HandleEventSubCallback(rr, req)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 for %s timestamp, got %d", tc.name, rr.Code)
			}
		})
	}
}

func TestHandleEventSubCallback_VerificationAndNotificationDedup(t *testing.T) {
	logger := zap.NewNop()
	hub := websocket.NewHub(logger)
	hub.Broadcast = make(chan []byte, 8)
	defer hub.Stop()

	cfg := &config.Config{
		Twitch: config.TwitchConfig{WebhookSecret: "super-secret"},
	}
	cfg.Overlay.Enable = true
	cfg.Overlay.Alerts.HTML = true

	c := &Client{
		config: cfg,
		hub:    hub,
		logger: logger,
	}

	// 1. Valid verification challenge
	challengeBody := []byte(`{"challenge":"verify-me-123"}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/twitch", bytes.NewReader(challengeBody))
	req.Header.Set("Twitch-Eventsub-Message-Type", "webhook_callback_verification")
	signEventSubRequest(req, "super-secret", "msg-ver-1", time.Now().UTC().Format(time.RFC3339Nano), challengeBody)

	rr := httptest.NewRecorder()
	c.HandleEventSubCallback(rr, req)
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != "verify-me-123" {
		t.Fatalf("verification failed: status=%d body=%q", rr.Code, rr.Body.String())
	}

	// 2. Duplicate notification with same Twitch-Eventsub-Message-Id should only broadcast once
	notifBody := []byte(`{"subscription":{"type":"channel.follow"},"event":{"user_name":"alice"}}`)
	ts := time.Now().UTC().Format(time.RFC3339Nano)

	for attempt := 0; attempt < 2; attempt++ {
		nReq := httptest.NewRequest(http.MethodPost, "/webhooks/twitch", bytes.NewReader(notifBody))
		nReq.Header.Set("Twitch-Eventsub-Message-Type", "notification")
		signEventSubRequest(nReq, "super-secret", "msg-follow-dup-1", ts, notifBody)

		nRR := httptest.NewRecorder()
		c.HandleEventSubCallback(nRR, nReq)
		if nRR.Code != http.StatusOK {
			t.Fatalf("attempt %d: expected 200 OK, got %d", attempt, nRR.Code)
		}
	}

	if got := len(hub.Broadcast); got != 1 {
		t.Fatalf("expected exactly 1 broadcast for duplicate Message-Id, got %d", got)
	}
}
