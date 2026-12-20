package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeYamlConfig_OrderPreserveAndPrune(t *testing.T) {
	tmp := t.TempDir()
	tmplPath := filepath.Join(tmp, "chatbridge.settings.template")
	existingPath := filepath.Join(tmp, "chatbridge.settings")

	tmplYAML := `# Top header
server:
  base_url: "https://default.example"
  port: "8000"
overlay:
  enable: yes
  alerts:
    html: yes
    volume: 75
`
	existingYAML := `server:
  base_url: "https://custom.user.domain"
  test_port: "8001"
  port: "9000"
obsolete_section:
  foo: "bar"
overlay:
  enable: no
  gps:
    html: yes
    event_type: "gps"
  alerts:
    volume: 40
`

	if err := os.WriteFile(tmplPath, []byte(tmplYAML), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingPath, []byte(existingYAML), 0644); err != nil {
		t.Fatal(err)
	}

	if err := mergeYamlConfig(existingPath, tmplPath); err != nil {
		t.Fatalf("mergeYamlConfig failed: %v", err)
	}

	outBytes, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(outBytes)

	// 1. User values must NEVER be overwritten
	if !strings.Contains(out, `base_url: "https://custom.user.domain"`) {
		t.Errorf("expected custom base_url to be preserved, got:\n%s", out)
	}
	if !strings.Contains(out, `port: "9000"`) {
		t.Errorf("expected custom port 9000 to be preserved, got:\n%s", out)
	}
	if !strings.Contains(out, "enable: no") {
		t.Errorf("expected custom overlay.enable=no to be preserved, got:\n%s", out)
	}
	if !strings.Contains(out, "volume: 40") {
		t.Errorf("expected custom volume=40 to be preserved, got:\n%s", out)
	}

	// 2. Missing key (alerts.html) must be inserted in position before alerts.volume
	idxHTML := strings.Index(out, "html: yes")
	idxVol := strings.Index(out, "volume: 40")
	if idxHTML == -1 || idxVol == -1 || idxHTML > idxVol {
		t.Errorf("expected alerts.html to be inserted before alerts.volume:\n%s", out)
	}

	// 3. Obsolete keys (test_port, obsolete_section, legacy overlay.gps) must be pruned
	if strings.Contains(out, "test_port") || strings.Contains(out, "obsolete_section") || strings.Contains(out, "gps:") || strings.Contains(out, "event_type") {
		t.Errorf("expected obsolete keys test_port, obsolete_section, and overlay.gps to be removed, got:\n%s", out)
	}
}

func TestMergeKeyValueFrontendSettings(t *testing.T) {
	tmp := t.TempDir()
	tmplPath := filepath.Join(tmp, "frontend.settings.template")
	existingPath := filepath.Join(tmp, "frontend.settings")

	tmpl := `# Frontend config
bind_address=0.0.0.0
bind_port=8090
CB_GUI_USER=frontend
CB_GUI_PASS=frontend
`
	existing := `bind_port=9999
OLD_UNUSED_KEY=123
CB_GUI_USER=myuser
CB_GUI_PASS=mypass
`
	if err := os.WriteFile(tmplPath, []byte(tmpl), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingPath, []byte(existing), 0644); err != nil {
		t.Fatal(err)
	}

	if err := mergeYamlConfig(existingPath, tmplPath); err != nil {
		t.Fatalf("mergeYamlConfig on KEY=VALUE failed: %v", err)
	}

	outBytes, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(outBytes)

	if !strings.Contains(out, "bind_address=0.0.0.0") || !strings.Contains(out, "bind_port=9999") || !strings.Contains(out, "CB_GUI_USER=myuser") {
		t.Errorf("unexpected merged KEY=VALUE content:\n%s", out)
	}
	if strings.Contains(out, "OLD_UNUSED_KEY") {
		t.Errorf("expected OLD_UNUSED_KEY to be removed:\n%s", out)
	}
}

func TestInstallStaticAssetsRemovesLegacyGPSOverlays(t *testing.T) {
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "src")
	srcStatic := filepath.Join(srcRoot, "static")
	destStatic := filepath.Join(tmp, "opt", "static")
	if err := os.MkdirAll(srcStatic, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(destStatic, 0755); err != nil {
		t.Fatal(err)
	}

	// Seed source with current overlay and dest with obsolete GPS overlays
	if err := os.WriteFile(filepath.Join(srcStatic, "alerts_overlay.html"), []byte("<html>alerts</html>"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, old := range []string{"gps_overlay.html", "gps_overlay.js"} {
		if err := os.WriteFile(filepath.Join(destStatic, old), []byte("legacy"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	installStaticAssets(srcRoot, srcRoot, destStatic)

	if _, err := os.Stat(filepath.Join(destStatic, "alerts_overlay.html")); err != nil {
		t.Fatalf("expected alerts_overlay.html to be installed: %v", err)
	}
	for _, old := range []string{"gps_overlay.html", "gps_overlay.js"} {
		if _, err := os.Stat(filepath.Join(destStatic, old)); !os.IsNotExist(err) {
			t.Errorf("expected legacy %s to be removed on upgrade", old)
		}
	}
}

func TestGenerateSystemdUnitsHardening(t *testing.T) {
	backend := GenerateSystemdUnit("/opt/VLX_ChatBridge", "/opt/VLX_ChatBridge/etc/chatbridge.settings", "chatbridge")
	for _, want := range []string{
		"User=chatbridge",
		"Group=chatbridge",
		"ProtectSystem=strict",
		"ReadWritePaths=/opt/VLX_ChatBridge/var /opt/VLX_ChatBridge/etc -/opt/sockets",
		"ProtectHome=true",
		"PrivateTmp=true",
		"NoNewPrivileges=true",
		"UMask=0077",
	} {
		if !strings.Contains(backend, want) {
			t.Errorf("chatbridge backend unit missing %q:\n%s", want, backend)
		}
	}
	if strings.Contains(backend, "MemoryDenyWriteExecute=true") {
		t.Errorf("chatbridge backend unit must NOT enable MemoryDenyWriteExecute=true (CGO libdave + ffmpeg)")
	}

	frontend := GenerateFrontendSystemdUnit("/opt/VLX_ChatBridge", "/opt/VLX_ChatBridge/etc/frontend.settings", "chatbridge")
	for _, want := range []string{
		"User=chatbridge",
		"ProtectSystem=strict",
		"ProtectHome=true",
		"PrivateTmp=true",
		"MemoryDenyWriteExecute=true",
		"NoNewPrivileges=true",
	} {
		if !strings.Contains(frontend, want) {
			t.Errorf("chatbridge frontend unit missing %q:\n%s", want, frontend)
		}
	}
	if strings.Contains(frontend, "ReadWritePaths=") {
		t.Errorf("chatbridge frontend unit should be read-only:\n%s", frontend)
	}

	// Verify SyncSystemdUnitFile lifecycle: created -> unchanged -> updated
	unitPath := filepath.Join(t.TempDir(), "chatbridge.service")
	st, ch, err := SyncSystemdUnitFile(unitPath, backend)
	if err != nil || st != "created" || !ch {
		t.Fatalf("expected created/true, got %q/%v err=%v", st, ch, err)
	}
	st, ch, err = SyncSystemdUnitFile(unitPath, backend)
	if err != nil || st != "unchanged" || ch {
		t.Fatalf("expected unchanged/false, got %q/%v err=%v", st, ch, err)
	}
	st, ch, err = SyncSystemdUnitFile(unitPath, backend+"\n# updated\n")
	if err != nil || st != "updated" || !ch {
		t.Fatalf("expected updated/true, got %q/%v err=%v", st, ch, err)
	}
}
