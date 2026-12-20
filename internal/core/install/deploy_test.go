package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectInstallMode_ChatBridge(t *testing.T) {
	baseDir := t.TempDir()
	systemdDir := t.TempDir()

	if isUpdate, u := DetectInstallMode(baseDir, systemdDir); isUpdate || u != "" {
		t.Fatalf("expected fresh install, got isUpdate=%v user=%q", isUpdate, u)
	}

	unit := "[Service]\nUser=cbuser\nExecStart=/opt/VLX_ChatBridge/bin/VLX_ChatBridge\n"
	_ = os.WriteFile(filepath.Join(systemdDir, "chatbridge.service"), []byte(unit), 0644)

	isUpdate, u := DetectInstallMode(baseDir, systemdDir)
	if !isUpdate || u != "cbuser" {
		t.Fatalf("expected update with user 'cbuser', got isUpdate=%v user=%q", isUpdate, u)
	}
}

func TestRunDoctor_ChatBridge_DetectsSecretsCGIBindsAndDrift(t *testing.T) {
	srcDir := t.TempDir()
	baseDir := t.TempDir()
	systemdDir := t.TempDir()
	sockDir := t.TempDir()
	_ = os.Chmod(sockDir, 0777)

	etcDir := filepath.Join(baseDir, "etc")
	varDir := filepath.Join(baseDir, "var")
	ownerDir := filepath.Join(baseDir, "static", "chat", "owner")
	_ = os.MkdirAll(etcDir, 0755)
	_ = os.MkdirAll(varDir, 0755)
	_ = os.MkdirAll(ownerDir, 0755)
	_ = os.Chmod(etcDir, 0755)

	cfgYAML := `server:
  bind_address: "0.0.0.0"
  port: "8000"
control_api:
  bind_address: "0.0.0.0"
  port: "8760"
twitch:
  client_id: "my-client-id"
  webhook_secret: ""
`
	_ = os.WriteFile(filepath.Join(etcDir, "chatbridge.settings"), []byte(cfgYAML), 0644)
	_ = os.WriteFile(filepath.Join(etcDir, "frontend.settings"), []byte("bind_address=0.0.0.0\n"), 0644)
	_ = os.WriteFile(filepath.Join(ownerDir, "enable.json"), []byte(`{"actions":[{"url":"http://localhost/api/mediamtx-live"}]}`), 0644)
	_ = os.WriteFile(filepath.Join(systemdDir, "chatbridge.service"), []byte("[Service]\nUser=chatbridge\n"), 0644)

	findings := RunDoctor(DeployOptions{
		SourceDir:  srcDir,
		BaseDir:    baseDir,
		SystemdDir: systemdDir,
		SocketDir:  sockDir,
	}, "chatbridge", true)

	var lines []string
	for _, f := range findings {
		lines = append(lines, string(f.Severity)+":"+f.Message)
	}
	joined := strings.Join(lines, "\n")

	for _, want := range []string{
		"Backend binary not found",
		"world-accessible",
		"expected 0600",
		"server.bind_address is 0.0.0.0",
		"control_api.bind_address is 0.0.0.0",
		"twitch.webhook_secret is empty",
		"frontend.settings binds to 0.0.0.0",
		"legacy Apache CGI webhook",
		"differs from hardened template",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected doctor findings to contain %q, got:\n%s", want, joined)
		}
	}
}
