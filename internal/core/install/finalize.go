package install

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/exec"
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

func finalizeInstallation(etcDir, baseDir, chosenUser string) {
	fmt.Println("\nFinalizing installation...")

	varDir := filepath.Join(baseDir, "var")
	fmt.Println("Initializing database...")
	if err := initializeDatabase(varDir); err != nil {
		log.Printf("Warning: Failed to initialize database: %v", err)
	}

	// Update chatbridge_USER and database.path in settings only if unset or still at default
	settingsPath := filepath.Join(etcDir, "chatbridge.settings")
	if err := updateSettingIfDefault(settingsPath, "chatbridge_USER", chosenUser, "chatbridge"); err != nil {
		log.Printf("Warning: Failed to update chatbridge_USER in %s: %v", settingsPath, err)
	} else {
		fmt.Printf("Ensured chatbridge_USER in %s\n", settingsPath)
	}

	dbPath := filepath.Join(varDir, "chatbridge.db")
	if err := updateSettingIfDefault(settingsPath, "database.path", dbPath, "/opt/VLX_ChatBridge/var/chatbridge.db"); err != nil {
		log.Printf("Warning: Failed to update database path in %s: %v", settingsPath, err)
	} else {
		fmt.Printf("Ensured database.path in %s\n", settingsPath)
	}

	// Change ownership recursively
	fmt.Printf("Changing ownership of %s to user '%s'...\n", baseDir, chosenUser)
	cmd := exec.Command("chown", "-R", fmt.Sprintf("%s:", chosenUser), baseDir)
	if err := cmd.Run(); err != nil {
		log.Printf("Warning: Failed to change ownership of %s: %v", baseDir, err)
	} else {
		fmt.Println("Ownership changed successfully.")
	}

	// Best-effort: add chosenUser to the visionbridge group if it exists on the host
	// so /tmp/vlx_control.sock (0770) is accessible without manual group assignment.
	if err := exec.Command("getent", "group", "visionbridge").Run(); err == nil {
		if err := exec.Command("usermod", "-a", "-G", "visionbridge", chosenUser).Run(); err != nil {
			log.Printf("Warning: Failed to add '%s' to 'visionbridge' group: %v", chosenUser, err)
		} else {
			fmt.Printf("Added user '%s' to 'visionbridge' group for IPC socket access.\n", chosenUser)
		}
	}

	installSystemdService(baseDir, settingsPath, chosenUser)

	fmt.Println("\nInstallation complete.")
}

func GenerateSystemdUnit(baseDir, settingsPath, chosenUser string) string {
	return fmt.Sprintf(`[Unit]
Description=VLX ChatBridge Daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=%s
WorkingDirectory=%s
ExecStart=%s/bin/VLX_ChatBridge -config %s
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`, chosenUser, baseDir, baseDir, settingsPath)
}

func installSystemdService(baseDir, settingsPath, chosenUser string) {
	unitPath := "/etc/systemd/system/chatbridge.service"
	content := GenerateSystemdUnit(baseDir, settingsPath, chosenUser)
	if err := os.WriteFile(unitPath, []byte(content), 0644); err != nil {
		log.Printf("Warning: Failed to write systemd unit %s: %v", unitPath, err)
		return
	}
	fmt.Println("Installed systemd service at", unitPath)
	_ = exec.Command("systemctl", "daemon-reload").Run()
	if err := exec.Command("systemctl", "enable", "chatbridge.service").Run(); err != nil {
		log.Printf("Warning: Failed to enable chatbridge.service: %v", err)
	}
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
	return writeFileAtomic(settingsPath, out, 0640)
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
	return writeFileAtomic(settingsPath, out, 0640)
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
