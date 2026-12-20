package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"VLX_ChatBridge/internal/core/config"
)

func TestServerDoesNotRegisterLegacyGPSRoute(t *testing.T) {
	mux := http.NewServeMux()
	cfg := &config.Config{Server: config.ServerConfig{Port: "0"}}
	m := NewModule(cfg, nil, mux)
	if m.Name() != "Server" {
		t.Fatalf("expected module name Server, got %q", m.Name())
	}

	req := httptest.NewRequest(http.MethodPost, "/api/gps", bytes.NewBufferString(`{"lat":45.0,"lon":9.0}`))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 Not Found for removed /api/gps endpoint, got %d", rr.Code)
	}
}

func TestServerDefaultBindAddressIsLoopback(t *testing.T) {
	mux := http.NewServeMux()
	cfg := &config.Config{Server: config.ServerConfig{Port: "0"}}
	m := NewModule(cfg, nil, mux)
	if err := m.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = m.Stop() }()

	if m.server == nil || m.server.Addr != "127.0.0.1:0" {
		t.Fatalf("expected default server bind 127.0.0.1:0, got %+v", m.server)
	}
}
