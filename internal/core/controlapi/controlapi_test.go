package controlapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/module"
)

const testSettingsYAML = `modules:
  server_enabled: yes
  chatflow_enabled: yes
  audiobridge_enabled: no
  streaming_enabled: no
  audio_source_enabled: no
  connector_enabled: no
overlay:
  enable: yes
  emotes:
    html: yes
  alerts:
    html: yes
    discord: no
    streaming: no
    volume: 100
  chat:
    html: yes
    discord: no
    streaming: no
    volume: 80
  scenes:
    enable: yes
    html: yes
    discord: no
    streaming: no
    volume: 90
audio_source:
  enable: no
  discord: no
  streaming: no
discord:
  streaming: no
streaming:
  enable: no
  volume: 75
connector:
  ipc_control_out: no
announce:
  enable: no
  end_enable: no
  embed_enable: yes
  twitch:
    enable: yes
  youtube:
    enable: yes
`

func setupTestControlAPI(t *testing.T) (*Server, *config.Config, string) {
	t.Helper()
	tmp := t.TempDir()
	etcDir := filepath.Join(tmp, "etc")
	if err := os.MkdirAll(etcDir, 0755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(etcDir, "chatbridge.settings")
	if err := os.WriteFile(cfgPath, []byte(testSettingsYAML), 0644); err != nil {
		t.Fatal(err)
	}

	ownerCmdDir := filepath.Join(tmp, "static", "chat", "owner")
	if err := os.MkdirAll(ownerCmdDir, 0755); err != nil {
		t.Fatal(err)
	}
	macroJSON := `{"description":"Switch scene","actions":[{"transport":"ipc","action":"scene","target":"main"}]}`
	if err := os.WriteFile(filepath.Join(ownerCmdDir, "cam1.json"), []byte(macroJSON), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ChatBridgeDIR = tmp

	mgr := module.NewManager()
	srv := New(cfgPath, "127.0.0.1", "0", "", "", mgr, func() {})
	srv.SetLiveConfig(cfg)
	return srv, cfg, cfgPath
}

func TestLiveFeatureToggleAndVolume(t *testing.T) {
	srv, cfg, _ := setupTestControlAPI(t)

	// 1. Toggle overlay.alerts.discord live without requiring restart
	body := bytes.NewBufferString(`{"key":"overlay.alerts.discord","enabled":true}`)
	req := httptest.NewRequest(http.MethodPost, "/api/feature", body)
	rr := httptest.NewRecorder()
	srv.httpSrv.Handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /api/feature, got %d: %s", rr.Code, rr.Body.String())
	}
	var featResp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &featResp); err != nil {
		t.Fatal(err)
	}
	if featResp["restart_required"] != false {
		t.Fatalf("expected restart_required=false when liveCfg is attached, got %v", featResp["restart_required"])
	}
	if !bool(cfg.Overlay.Alerts.Discord) {
		t.Fatalf("expected liveCfg.Overlay.Alerts.Discord to be updated in memory to true")
	}

	// 2. Update volume via /api/volume
	volBody := bytes.NewBufferString(`{"key":"overlay.alerts.volume","value":55}`)
	volReq := httptest.NewRequest(http.MethodPost, "/api/volume", volBody)
	volRR := httptest.NewRecorder()
	srv.httpSrv.Handler.ServeHTTP(volRR, volReq)

	if volRR.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /api/volume, got %d: %s", volRR.Code, volRR.Body.String())
	}
	if cfg.Overlay.Alerts.Volume != 55 {
		t.Fatalf("expected liveCfg.Overlay.Alerts.Volume=55, got %d", cfg.Overlay.Alerts.Volume)
	}

	// 3. Removed legacy overlay.gps.html toggle must be rejected and absent from /api/status
	gpsBody := bytes.NewBufferString(`{"key":"overlay.gps.html","enabled":true}`)
	gpsReq := httptest.NewRequest(http.MethodPost, "/api/feature", gpsBody)
	gpsRR := httptest.NewRecorder()
	srv.httpSrv.Handler.ServeHTTP(gpsRR, gpsReq)
	if gpsRR.Code != http.StatusNotFound {
		t.Fatalf("expected 404 Not Found for removed overlay.gps.html toggle, got %d", gpsRR.Code)
	}

	statusReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	statusRR := httptest.NewRecorder()
	srv.httpSrv.Handler.ServeHTTP(statusRR, statusReq)
	if statusRR.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /api/status, got %d", statusRR.Code)
	}
	var statusResp struct {
		Features []struct {
			Key string `json:"key"`
		} `json:"features"`
	}
	if err := json.Unmarshal(statusRR.Body.Bytes(), &statusResp); err != nil {
		t.Fatal(err)
	}
	if len(statusResp.Features) != 23 {
		t.Fatalf("expected 23 feature flags in /api/status, got %d", len(statusResp.Features))
	}
	for _, f := range statusResp.Features {
		if f.Key == "overlay.gps.html" {
			t.Fatalf("unexpected legacy overlay.gps.html feature in /api/status")
		}
	}
}

func TestCommandsListAndRun(t *testing.T) {
	srv, _, _ := setupTestControlAPI(t)

	// 1. List commands
	req := httptest.NewRequest(http.MethodGet, "/api/commands", nil)
	rr := httptest.NewRecorder()
	srv.httpSrv.Handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /api/commands, got %d: %s", rr.Code, rr.Body.String())
	}
	var listResp struct {
		Commands []commandItem `json:"commands"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Commands) != 1 || listResp.Commands[0].Name != "cam1" {
		t.Fatalf("expected 1 command 'cam1', got %+v", listResp.Commands)
	}

	// 2. Run command
	runReq := httptest.NewRequest(http.MethodPost, "/api/commands/run", bytes.NewBufferString(`{"name":"!cam1"}`))
	runRR := httptest.NewRecorder()
	srv.httpSrv.Handler.ServeHTTP(runRR, runReq)
	if runRR.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /api/commands/run, got %d: %s", runRR.Code, runRR.Body.String())
	}
}
