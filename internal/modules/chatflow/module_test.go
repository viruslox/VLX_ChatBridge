package chatflow

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"VLX_ChatBridge/internal/core/config"
	"VLX_ChatBridge/internal/core/module"
)

func TestReloadCommandsAndPublicMuxSanity(t *testing.T) {
	tmp := t.TempDir()
	ownerDir := filepath.Join(tmp, "static", "chat", "owner")
	if err := os.MkdirAll(ownerDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ownerDir, "ping.mp3"), []byte("fake"), 0644); err != nil {
		t.Fatal(err)
	}

	manager := module.NewManager()
	cfg := &config.Config{
		ChatBridgeDIR: tmp,
	}
	mux := http.NewServeMux()
	cfModule := NewModule(cfg, manager, mux)
	manager.Register(cfModule)

	count, err := cfModule.ReloadCommands()
	if err != nil {
		t.Fatalf("ReloadCommands returned unexpected error: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 scanned command, got %d", count)
	}
}
