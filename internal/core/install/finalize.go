package install

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	_ "github.com/mattn/go-sqlite3"
	"gopkg.in/yaml.v3"
)

func initializeDatabase(varDir string) error {
	dbPath := filepath.Join(varDir, "chatbridge.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer db.Close()

	queries := []string{
		`CREATE TABLE IF NOT EXISTS twitch_credentials (
			user_id TEXT PRIMARY KEY,
			access_token TEXT NOT NULL,
			refresh_token TEXT NOT NULL,
			expires_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS twitch_subscriptions (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			event_type TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS youtube_state (
			channel_id TEXT PRIMARY KEY,
			live_chat_id TEXT,
			next_page_token TEXT,
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS announce_log (
			platform TEXT NOT NULL,
			stream_id TEXT NOT NULL,
			announced_at DATETIME NOT NULL,
			PRIMARY KEY (platform, stream_id)
		);`,
	}

	for _, query := range queries {
		if _, err := db.Exec(query); err != nil {
			return fmt.Errorf("failed to execute query: %s, error: %w", query, err)
		}
	}

	return nil
}

func finalizeInstallation(etcDir, baseDir, systemdDir, chosenUser string, frontendInstalled bool) {
	if systemdDir == "" {
		systemdDir = "/etc/systemd/system"
	}
	fmt.Println("\nFinalizing installation...")

	varDir := filepath.Join(baseDir, "var")
	fmt.Println("Initializing database...")
	if err := initializeDatabase(varDir); err != nil {
		log.Printf("Warning: Failed to initialize database: %v", err)
	}

	// Update chatbridge_USER, chatbridge_DIR, and database.path in settings only if unset or still at default
	settingsPath := filepath.Join(etcDir, "chatbridge.settings")
	if err := updateSettingIfDefault(settingsPath, "chatbridge_USER", chosenUser, "chatbridge"); err != nil {
		log.Printf("Warning: Failed to update chatbridge_USER in %s: %v", settingsPath, err)
	} else {
		fmt.Printf("Ensured chatbridge_USER in %s\n", settingsPath)
	}
	if err := updateSettingIfDefault(settingsPath, "chatbridge_DIR", baseDir, "/opt/VLX_ChatBridge"); err != nil {
		log.Printf("Warning: Failed to update chatbridge_DIR in %s: %v", settingsPath, err)
	} else {
		fmt.Printf("Ensured chatbridge_DIR in %s\n", settingsPath)
	}

	dbPath := filepath.Join(varDir, "chatbridge.db")
	if err := updateSettingIfDefault(settingsPath, "database.path", dbPath, "/opt/VLX_ChatBridge/var/chatbridge.db"); err != nil {
		log.Printf("Warning: Failed to update database path in %s: %v", settingsPath, err)
	} else {
		fmt.Printf("Ensured database.path in %s\n", settingsPath)
	}

	// Enforce secure permissions on settings files even on upgrade from older installs
	for _, name := range []string{"chatbridge.settings", "frontend.settings"} {
		p := filepath.Join(etcDir, name)
		if _, err := os.Stat(p); err == nil {
			_ = os.Chmod(p, 0600)
		}
	}

	// Change ownership recursively
	fmt.Printf("Changing ownership of %s to user '%s'...\n", baseDir, chosenUser)
	cmd := exec.Command("chown", "-R", fmt.Sprintf("%s:", chosenUser), baseDir)
	if err := cmd.Run(); err != nil {
		log.Printf("Warning: Failed to change ownership of %s: %v", baseDir, err)
	} else {
		fmt.Println("Ownership changed successfully.")
	}

	// Best-effort: add chosenUser to visionbridge and frameflow groups if present on the host
	// so /opt/sockets/vlx_control.sock (0770) is accessible regardless of installation order.
	for _, grp := range []string{"visionbridge", "frameflow"} {
		if err := exec.Command("getent", "group", grp).Run(); err == nil {
			if err := exec.Command("usermod", "-a", "-G", grp, chosenUser).Run(); err != nil {
				log.Printf("Warning: Failed to add '%s' to '%s' group: %v", chosenUser, grp, err)
			} else {
				fmt.Printf("Added user '%s' to '%s' group for IPC socket access.\n", chosenUser, grp)
			}
		}
	}

	// Ensure /opt/sockets exists (0770, group frameflow if present) so chatbridge.service
	// mounts ReadWritePaths=... -/opt/sockets cleanly even on first boot before VisionBridge.
	if err := os.MkdirAll("/opt/sockets", 0770); err == nil {
		_ = os.Chmod("/opt/sockets", 0770)
		if err := exec.Command("getent", "group", "frameflow").Run(); err == nil {
			_ = exec.Command("chgrp", "frameflow", "/opt/sockets").Run()
		}
	}

	// Sync & enable systemd services (creates missing units and updates existing ones on upgrades)
	updatedUnits := make([]string, 0, 2)
	if changed := syncSystemdUnit(
		filepath.Join(systemdDir, "chatbridge.service"),
		"chatbridge.service",
		GenerateSystemdUnit(baseDir, settingsPath, chosenUser),
	); changed {
		updatedUnits = append(updatedUnits, "chatbridge.service")
	}

	if frontendInstalled {
		frontendSettings := filepath.Join(etcDir, "frontend.settings")
		if changed := syncSystemdUnit(
			filepath.Join(systemdDir, "chatbridge-frontend.service"),
			"chatbridge-frontend.service",
			GenerateFrontendSystemdUnit(baseDir, frontendSettings, chosenUser),
		); changed {
			updatedUnits = append(updatedUnits, "chatbridge-frontend.service")
		}
	}

	if len(updatedUnits) > 0 {
		_ = exec.Command("systemctl", "daemon-reload").Run()
		for _, u := range updatedUnits {
			if err := exec.Command("systemctl", "enable", u).Run(); err != nil {
				log.Printf("Warning: Failed to enable %s: %v", u, err)
			}
		}
	}
}

func resolvePrimaryGroup(username string) string {
	if u, err := user.Lookup(username); err == nil && u.Gid != "" {
		if g, gErr := user.LookupGroupId(u.Gid); gErr == nil && g.Name != "" {
			return g.Name
		}
	}
	return username
}

// GenerateSystemdUnit renders the hardened systemd unit file for the main VLX_ChatBridge daemon.
// Note: MemoryDenyWriteExecute is intentionally omitted to avoid breaking CGO libdave.so or FFmpeg subprocesses.
func GenerateSystemdUnit(baseDir, settingsPath, chosenUser string) string {
	chosenGroup := resolvePrimaryGroup(chosenUser)
	return fmt.Sprintf(`[Unit]
Description=VLX ChatBridge Daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=%s
Group=%s
WorkingDirectory=%s
ExecStart=%s/bin/VLX_ChatBridge -config %s
Restart=always
RestartSec=3

# Systemd sandboxing (CGO libdave + FFmpeg compatible profile)
ProtectSystem=strict
ReadWritePaths=%s/var %s/etc -/opt/sockets
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
UMask=0077
NoNewPrivileges=true
CapabilityBoundingSet=
AmbientCapabilities=
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectKernelLogs=true
ProtectControlGroups=true
ProtectClock=true
ProtectHostname=true
RestrictNamespaces=true
RestrictRealtime=true
RestrictSUIDSGID=true
LockPersonality=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
SystemCallArchitectures=native
SystemCallErrorNumber=EPERM
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources

[Install]
WantedBy=multi-user.target
`, chosenUser, chosenGroup, baseDir, baseDir, settingsPath, baseDir, baseDir)
}

// GenerateFrontendSystemdUnit renders the hardened systemd unit file for VLX_ChatBridge_frontend.
func GenerateFrontendSystemdUnit(baseDir, frontendSettingsPath, chosenUser string) string {
	chosenGroup := resolvePrimaryGroup(chosenUser)
	return fmt.Sprintf(`[Unit]
Description=VLX ChatBridge Web Control Panel
After=network-online.target chatbridge.service
Wants=network-online.target

[Service]
Type=simple
User=%s
Group=%s
WorkingDirectory=%s
ExecStart=%s/bin/VLX_ChatBridge_frontend -config %s
Restart=always
RestartSec=3

# Systemd sandboxing (read-only pure Go reverse proxy)
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
UMask=0077
NoNewPrivileges=true
CapabilityBoundingSet=
AmbientCapabilities=
MemoryDenyWriteExecute=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectKernelLogs=true
ProtectControlGroups=true
ProtectClock=true
ProtectHostname=true
RestrictNamespaces=true
RestrictRealtime=true
RestrictSUIDSGID=true
LockPersonality=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
SystemCallArchitectures=native
SystemCallErrorNumber=EPERM
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources

[Install]
WantedBy=multi-user.target
`, chosenUser, chosenGroup, baseDir, baseDir, frontendSettingsPath)
}

// SyncSystemdUnitFile compares content against unitPath and atomically writes
// the unit file (0644) only if missing or changed, returning ("created"|"updated"|"unchanged", changed, err).
func SyncSystemdUnitFile(unitPath, content string) (string, bool, error) {
	existing, err := os.ReadFile(unitPath)
	if err == nil {
		if string(existing) == content {
			return "unchanged", false, nil
		}
		if writeErr := writeFileAtomic(unitPath, []byte(content), 0644); writeErr != nil {
			return "", false, writeErr
		}
		_ = os.Chmod(unitPath, 0644)
		return "updated", true, nil
	}
	if !os.IsNotExist(err) {
		return "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0755); err != nil {
		return "", false, err
	}
	if writeErr := writeFileAtomic(unitPath, []byte(content), 0644); writeErr != nil {
		return "", false, writeErr
	}
	_ = os.Chmod(unitPath, 0644)
	return "created", true, nil
}

func syncSystemdUnit(unitPath, unitName, content string) bool {
	status, changed, err := SyncSystemdUnitFile(unitPath, content)
	if err != nil {
		log.Printf("Warning: Failed to sync systemd unit %s: %v", unitPath, err)
		return false
	}
	fmt.Printf("Systemd unit %s (%s): %s\n", unitName, unitPath, status)
	return changed
}

func updateSettingIfDefault(settingsPath, key, value, defaultVal string) error {
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}

	if len(root.Content) > 0 && root.Content[0].Kind == yaml.MappingNode {
		mapping := root.Content[0]
		keys := strings.Split(key, ".")
		cur := retrieveScalarValue(mapping, keys)
		if cur != "" && cur != defaultVal {
			return nil // preserve user-customized setting
		}
		updateNested(mapping, keys, value)
	}

	out, err := yaml.Marshal(&root)
	if err != nil {
		return err
	}
	return writeFileAtomic(settingsPath, out, 0600)
}

func retrieveScalarValue(mapping *yaml.Node, keys []string) string {
	cur := mapping
	for _, k := range keys {
		if cur.Kind != yaml.MappingNode {
			return ""
		}
		var next *yaml.Node
		for i := 0; i+1 < len(cur.Content); i += 2 {
			if cur.Content[i].Value == k {
				next = cur.Content[i+1]
				break
			}
		}
		if next == nil {
			return ""
		}
		cur = next
	}
	if cur.Kind == yaml.ScalarNode {
		return cur.Value
	}
	return ""
}

func updateSetting(settingsPath, key, value string) error {
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // File doesn't exist, nothing to update
		}
		return err
	}

	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}

	if len(root.Content) > 0 && root.Content[0].Kind == yaml.MappingNode {
		mapping := root.Content[0]
		keys := strings.Split(key, ".")

		updateNested(mapping, keys, value)
	}

	out, err := yaml.Marshal(&root)
	if err != nil {
		return err
	}
	return writeFileAtomic(settingsPath, out, 0600)
}

func updateNested(mapping *yaml.Node, keys []string, value string) {
	if len(keys) == 0 {
		return
	}

	currentKey := keys[0]
	found := false

	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == currentKey {
			found = true
			if len(keys) == 1 {
				mapping.Content[i+1].Value = value
				mapping.Content[i+1].Style = 0
			} else {
				if mapping.Content[i+1].Kind == yaml.MappingNode {
					updateNested(mapping.Content[i+1], keys[1:], value)
				}
			}
			break
		}
	}

	if !found {
		if len(keys) == 1 {
			keyNode := &yaml.Node{Kind: yaml.ScalarNode, Value: currentKey}
			valNode := &yaml.Node{Kind: yaml.ScalarNode, Value: value}
			mapping.Content = append(mapping.Content, keyNode, valNode)
		} else {
			keyNode := &yaml.Node{Kind: yaml.ScalarNode, Value: currentKey}
			valNode := &yaml.Node{Kind: yaml.MappingNode}
			mapping.Content = append(mapping.Content, keyNode, valNode)
			updateNested(valNode, keys[1:], value)
		}
	}
}
