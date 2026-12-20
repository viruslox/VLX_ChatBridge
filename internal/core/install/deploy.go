package install

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"VLX_ChatBridge/internal/core/config"
)

// Severity classifies a pre-flight or post-flight diagnostic finding.
type Severity string

const (
	SeverityOK    Severity = "OK"
	SeverityWarn  Severity = "WARN"
	SeverityError Severity = "ERROR"
)

// Finding describes a single check result produced by the deploy doctor.
type Finding struct {
	Severity Severity
	Area     string
	Message  string
	Hint     string
}

// DeployOptions controls the standalone ./deploy binary for VLX_ChatBridge.
type DeployOptions struct {
	CheckOnly  bool
	AutoYes    bool
	NoStart    bool
	SourceDir  string
	BaseDir    string
	SystemdDir string
	SocketDir  string
}

// DefaultDeployOptions returns production defaults rooted at the executable directory.
func DefaultDeployOptions() DeployOptions {
	srcDir := "."
	if exe, err := os.Executable(); err == nil {
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
			exe = resolved
		}
		srcDir = filepath.Dir(exe)
	}
	return DeployOptions{
		SourceDir:  srcDir,
		BaseDir:    "/opt/VLX_ChatBridge",
		SystemdDir: "/etc/systemd/system",
		SocketDir:  "/opt/sockets",
	}
}

// DetectInstallMode reports whether VLX_ChatBridge is already installed and extracts
// the configured service User= from chatbridge.service if present.
func DetectInstallMode(baseDir, systemdDir string) (isUpdate bool, existingUser string) {
	unitPath := filepath.Join(systemdDir, "chatbridge.service")
	if raw, err := os.ReadFile(unitPath); err == nil {
		isUpdate = true
		existingUser = parseSystemdUnitField(string(raw), "User")
	}
	if _, err := os.Stat(filepath.Join(baseDir, "bin", "VLX_ChatBridge")); err == nil {
		isUpdate = true
	}
	if _, err := os.Stat(filepath.Join(baseDir, "etc", "chatbridge.settings")); err == nil {
		isUpdate = true
	}
	return isUpdate, existingUser
}

func parseSystemdUnitField(content, key string) string {
	prefix := key + "="
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		}
	}
	return ""
}

// RunDoctor inspects binaries, ffmpeg/libdave dependencies, permissions, YAML config,
// EventSub secret hygiene, legacy CGI references, group memberships, and systemd unit drift.
func RunDoctor(opts DeployOptions, serviceUser string, isUpdate bool) []Finding {
	var findings []Finding

	// 1. Built binaries
	backendBin := filepath.Join(opts.SourceDir, "VLX_ChatBridge")
	if info, err := os.Stat(backendBin); err != nil || info.IsDir() {
		sev := SeverityError
		if opts.CheckOnly && isUpdate {
			sev = SeverityWarn
		}
		findings = append(findings, Finding{
			Severity: sev,
			Area:     "build",
			Message:  fmt.Sprintf("Backend binary not found at %s", backendBin),
			Hint:     "Run ./build.sh as a non-root user before running ./deploy as root",
		})
	} else {
		findings = append(findings, Finding{Severity: SeverityOK, Area: "build", Message: "Backend binary VLX_ChatBridge ready"})
		// Check if libdave.so resolves (or is already bundled)
		if lddOut, lddErr := exec.Command("ldd", backendBin).CombinedOutput(); lddErr == nil {
			outStr := string(lddOut)
			if strings.Contains(outStr, "libdave.so => not found") {
				if _, libErr := os.Stat(filepath.Join(opts.BaseDir, "lib", "libdave.so")); libErr != nil {
					findings = append(findings, Finding{
						Severity: SeverityWarn,
						Area:     "deps",
						Message:  "libdave.so not in default loader path (deploy will search the build user's ~/.local/lib)",
						Hint:     "Ensure ./build.sh installed libdave into $HOME/.local/lib",
					})
				}
			}
		}
	}

	frontendBin := filepath.Join(opts.SourceDir, "VLX_ChatBridge_frontend")
	if info, err := os.Stat(frontendBin); err != nil || info.IsDir() {
		findings = append(findings, Finding{
			Severity: SeverityWarn,
			Area:     "build",
			Message:  fmt.Sprintf("Frontend binary not found at %s (frontend will be skipped)", frontendBin),
			Hint:     "Run ./build.sh to compile VLX_ChatBridge_frontend",
		})
	} else {
		findings = append(findings, Finding{Severity: SeverityOK, Area: "build", Message: "Frontend binary VLX_ChatBridge_frontend ready"})
	}

	// 2. Runtime prerequisites
	if _, err := exec.LookPath("systemctl"); err != nil {
		findings = append(findings, Finding{Severity: SeverityError, Area: "env", Message: "systemctl not found in PATH"})
	} else {
		findings = append(findings, Finding{Severity: SeverityOK, Area: "env", Message: "systemd available"})
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		findings = append(findings, Finding{
			Severity: SeverityWarn,
			Area:     "deps",
			Message:  "ffmpeg not found in PATH (required for audio alerts, streaming and AudioSource)",
			Hint:     "Install with: apt-get install -y ffmpeg",
		})
	} else {
		findings = append(findings, Finding{Severity: SeverityOK, Area: "deps", Message: "ffmpeg available"})
	}

	if !isUpdate {
		return findings
	}

	// 3. Directory & socket permissions
	for _, sub := range []string{"etc", "var"} {
		dirPath := filepath.Join(opts.BaseDir, sub)
		if info, err := os.Stat(dirPath); err == nil {
			if info.Mode().Perm()&0007 != 0 {
				findings = append(findings, Finding{
					Severity: SeverityWarn,
					Area:     "perms",
					Message:  fmt.Sprintf("%s has world-accessible permissions %04o (expected 0750)", dirPath, info.Mode().Perm()),
					Hint:     "Will be tightened to 0750 during deploy",
				})
			}
		}
	}
	if opts.SocketDir != "" {
		if info, err := os.Stat(opts.SocketDir); err != nil {
			findings = append(findings, Finding{
				Severity: SeverityWarn,
				Area:     "ipc",
				Message:  fmt.Sprintf("%s does not exist (will be created 0770)", opts.SocketDir),
			})
		} else if info.Mode().Perm()&0007 != 0 {
			findings = append(findings, Finding{
				Severity: SeverityWarn,
				Area:     "ipc",
				Message:  fmt.Sprintf("%s is world-accessible (%04o; expected 0770)", opts.SocketDir, info.Mode().Perm()),
			})
		}
	}

	// 4. Settings validation, permissions & security checks
	settingsPath := filepath.Join(opts.BaseDir, "etc", "chatbridge.settings")
	if info, err := os.Stat(settingsPath); err == nil {
		if info.Mode().Perm()&0077 != 0 {
			findings = append(findings, Finding{
				Severity: SeverityWarn,
				Area:     "perms",
				Message:  fmt.Sprintf("%s has mode %04o (expected 0600)", settingsPath, info.Mode().Perm()),
				Hint:     "Will be tightened to 0600 during deploy",
			})
		}
		cfg, cfgErr := config.LoadConfig(settingsPath)
		if cfgErr != nil {
			findings = append(findings, Finding{
				Severity: SeverityError,
				Area:     "config",
				Message:  fmt.Sprintf("Invalid chatbridge.settings: %v", cfgErr),
				Hint:     "Fix YAML syntax in " + settingsPath,
			})
		} else {
			findings = append(findings, Finding{Severity: SeverityOK, Area: "config", Message: "chatbridge.settings parses cleanly"})
			if cfg.Server.BindAddress == "0.0.0.0" || cfg.Server.BindAddress == "::" {
				findings = append(findings, Finding{
					Severity: SeverityWarn,
					Area:     "security",
					Message:  fmt.Sprintf("server.bind_address is %s (recommended: 127.0.0.1)", cfg.Server.BindAddress),
				})
			}
			if cfg.ControlAPI.BindAddr == "0.0.0.0" || cfg.ControlAPI.BindAddr == "::" {
				findings = append(findings, Finding{
					Severity: SeverityWarn,
					Area:     "security",
					Message:  fmt.Sprintf("control_api.bind_address is %s (recommended: 127.0.0.1)", cfg.ControlAPI.BindAddr),
				})
			}
			if strings.TrimSpace(cfg.Twitch.ClientID) != "" && strings.TrimSpace(cfg.Twitch.WebhookSecret) == "" {
				findings = append(findings, Finding{
					Severity: SeverityWarn,
					Area:     "security",
					Message:  "twitch.client_id is set but twitch.webhook_secret is empty (EventSub callbacks will be rejected with 401)",
					Hint:     "Set a strong random twitch.webhook_secret in " + settingsPath,
				})
			}
		}
	}

	frontendSettings := filepath.Join(opts.BaseDir, "etc", "frontend.settings")
	if info, err := os.Stat(frontendSettings); err == nil {
		if info.Mode().Perm()&0077 != 0 {
			findings = append(findings, Finding{
				Severity: SeverityWarn,
				Area:     "perms",
				Message:  fmt.Sprintf("%s has mode %04o (expected 0600)", frontendSettings, info.Mode().Perm()),
			})
		}
		if raw, rErr := os.ReadFile(frontendSettings); rErr == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "bind_address=") && (strings.HasSuffix(t, "=0.0.0.0") || strings.HasSuffix(t, "=::")) {
					findings = append(findings, Finding{
						Severity: SeverityWarn,
						Area:     "security",
						Message:  "frontend.settings binds to 0.0.0.0/:: (recommended: 127.0.0.1)",
					})
				}
			}
		}
	}

	// 5. Scan static/chat JSON multi-action commands for legacy Apache CGI endpoints
	chatStaticDir := filepath.Join(opts.BaseDir, "static", "chat")
	if _, err := os.Stat(chatStaticDir); err == nil {
		_ = filepath.WalkDir(chatStaticDir, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
				return nil
			}
			if raw, rErr := os.ReadFile(p); rErr == nil {
				content := string(raw)
				if strings.Contains(content, "/api/mediamtx-live") ||
					strings.Contains(content, "/api/mediamtx-offline") ||
					strings.Contains(content, "/api/visionbridge-control") {
					findings = append(findings, Finding{
						Severity: SeverityWarn,
						Area:     "security",
						Message:  fmt.Sprintf("Command JSON %s still calls legacy Apache CGI webhook", p),
						Hint:     "Migrate to VisionBridge native IPC set_egress_state or Control API /api/egress",
					})
				}
			}
			return nil
		})
	}

	// 6. Group memberships
	if serviceUser != "" {
		for _, grp := range []string{"frameflow", "visionbridge"} {
			if g, err := user.LookupGroup(grp); err == nil && g != nil {
				if !userInGroup(serviceUser, grp) {
					findings = append(findings, Finding{
						Severity: SeverityWarn,
						Area:     "groups",
						Message:  fmt.Sprintf("User '%s' is not in '%s' group (needed for IPC socket access)", serviceUser, grp),
						Hint:     fmt.Sprintf("Will run usermod -a -G %s %s during deploy", grp, serviceUser),
					})
				}
			}
		}
	}

	// 7. Systemd unit drift
	effectiveUser := serviceUser
	if effectiveUser == "" {
		effectiveUser = "chatbridge"
	}
	checkUnitDrift(&findings, filepath.Join(opts.SystemdDir, "chatbridge.service"),
		GenerateSystemdUnit(opts.BaseDir, settingsPath, effectiveUser))
	if _, err := os.Stat(filepath.Join(opts.SystemdDir, "chatbridge-frontend.service")); err == nil {
		checkUnitDrift(&findings, filepath.Join(opts.SystemdDir, "chatbridge-frontend.service"),
			GenerateFrontendSystemdUnit(opts.BaseDir, frontendSettings, effectiveUser))
	}

	return findings
}

func checkUnitDrift(findings *[]Finding, unitPath, expected string) {
	raw, err := os.ReadFile(unitPath)
	name := filepath.Base(unitPath)
	if err != nil {
		*findings = append(*findings, Finding{
			Severity: SeverityWarn,
			Area:     "systemd",
			Message:  fmt.Sprintf("%s missing (will be created)", name),
		})
		return
	}
	if string(raw) != expected {
		*findings = append(*findings, Finding{
			Severity: SeverityWarn,
			Area:     "systemd",
			Message:  fmt.Sprintf("%s differs from hardened template (will be updated)", name),
		})
	} else {
		*findings = append(*findings, Finding{Severity: SeverityOK, Area: "systemd", Message: fmt.Sprintf("%s up to date", name)})
	}
}

func userInGroup(username, groupName string) bool {
	out, err := exec.Command("id", "-nG", username).Output()
	if err != nil {
		return false
	}
	for _, g := range strings.Fields(string(out)) {
		if g == groupName {
			return true
		}
	}
	return false
}

func printFindings(findings []Finding) (errorsCount, warnsCount int) {
	fmt.Println("\n--- Environment & Inconsistency Check (Doctor) ---")
	for _, f := range findings {
		switch f.Severity {
		case SeverityError:
			errorsCount++
		case SeverityWarn:
			warnsCount++
		}
		fmt.Printf("  [%-5s] [%-8s] %s\n", f.Severity, f.Area, f.Message)
		if f.Hint != "" && f.Severity != SeverityOK {
			fmt.Printf("                     -> %s\n", f.Hint)
		}
	}
	fmt.Printf("Summary: %d error(s), %d warning(s)\n", errorsCount, warnsCount)
	return errorsCount, warnsCount
}

func askConfirm(prompt string, autoYes bool) bool {
	if autoYes {
		fmt.Printf("%s [auto-yes]\n", prompt)
		return true
	}
	reader := bufio.NewReader(os.Stdin)
	fmt.Printf("%s [y/N]: ", prompt)
	line, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes" || ans == "s" || ans == "si"
}

func isServiceActive(unit string) bool {
	return exec.Command("systemctl", "is-active", "--quiet", unit).Run() == nil
}

func stopServices(units []string) []string {
	var stopped []string
	for _, u := range units {
		if isServiceActive(u) {
			fmt.Printf("Stopping %s...\n", u)
			if err := exec.Command("systemctl", "stop", u).Run(); err != nil {
				fmt.Printf("  Warning: failed to stop %s: %v\n", u, err)
			} else {
				stopped = append(stopped, u)
			}
		}
	}
	return stopped
}

func startAndVerifyServices(units []string, healthURL string) error {
	var failed []string
	for _, u := range units {
		fmt.Printf("Starting %s...\n", u)
		if err := exec.Command("systemctl", "start", u).Run(); err != nil {
			fmt.Printf("  [ERROR] Failed to start %s: %v\n", u, err)
			failed = append(failed, u)
		}
	}
	if len(units) > 0 {
		time.Sleep(2 * time.Second)
	}
	for _, u := range units {
		if !isServiceActive(u) {
			fmt.Printf("  [ERROR] %s is NOT active after start! Last journal lines:\n", u)
			out, _ := exec.Command("journalctl", "-u", u, "-n", "20", "--no-pager").CombinedOutput()
			fmt.Println(string(out))
			failed = append(failed, u)
		} else {
			fmt.Printf("  [OK] %s is active.\n", u)
		}
	}
	if healthURL != "" && len(failed) == 0 {
		client := &http.Client{Timeout: 3 * time.Second}
		if resp, err := client.Get(healthURL); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				fmt.Printf("  [OK] Health probe %s -> 200 OK\n", healthURL)
			}
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("one or more services failed to start cleanly")
	}
	return nil
}

// RunDeploy executes the full unified 5-stage deploy workflow for VLX_ChatBridge.
func RunDeploy(opts DeployOptions) error {
	fmt.Println("====================================================")
	fmt.Println("  VLX_ChatBridge — Unified Deploy & Doctor")
	fmt.Println("====================================================")

	if os.Geteuid() != 0 {
		return fmt.Errorf("deploy must be run as root (switch to root with 'su -' and run /path/to/VLX_ChatBridge/deploy)")
	}

	isUpdate, existingUser := DetectInstallMode(opts.BaseDir, opts.SystemdDir)
	modeLabel := "INSTALL"
	if isUpdate {
		modeLabel = "UPDATE"
	}
	fmt.Printf("Detected mode: %s (target: %s)\n", modeLabel, opts.BaseDir)
	if existingUser != "" {
		fmt.Printf("Detected service user: %s\n", existingUser)
	}

	preFindings := RunDoctor(opts, existingUser, isUpdate)
	errCount, _ := printFindings(preFindings)

	if opts.CheckOnly {
		if errCount > 0 {
			return fmt.Errorf("doctor found %d error(s)", errCount)
		}
		return nil
	}
	if errCount > 0 {
		return fmt.Errorf("cannot proceed: resolve the %d [ERROR] item(s) above first", errCount)
	}

	stopOrder := []string{"chatbridge-frontend.service", "chatbridge.service"}
	activeBefore := []string{}
	for _, u := range stopOrder {
		if isServiceActive(u) {
			activeBefore = append(activeBefore, u)
		}
	}

	fmt.Println("\n--- Deployment Plan ---")
	fmt.Printf("  Action:          %s into %s\n", modeLabel, opts.BaseDir)
	if len(activeBefore) > 0 {
		fmt.Printf("  Stop before:     %s\n", strings.Join(activeBefore, ", "))
	}
	fmt.Println("  Update/Install:  binaries, libdave.so, static assets, merged *.settings (0600), hardened systemd units")
	if !opts.NoStart {
		fmt.Println("  After deploy:    reload systemd, start services & verify health")
	}

	if !askConfirm(fmt.Sprintf("\nProceed with VLX_ChatBridge %s?", modeLabel), opts.AutoYes) {
		fmt.Println("Aborted by user.")
		return nil
	}

	wasActive := map[string]bool{}
	if isUpdate {
		fmt.Println("\n--- Stopping Active Services ---")
		for _, u := range stopServices(stopOrder) {
			wasActive[u] = true
		}
	}

	fmt.Println("\n--- Installing / Updating Files ---")
	baseDir := opts.BaseDir
	binDir := filepath.Join(baseDir, "bin")
	libDir := filepath.Join(baseDir, "lib")
	etcDir := filepath.Join(baseDir, "etc")
	varDir := filepath.Join(baseDir, "var")
	staticDir := filepath.Join(baseDir, "static")

	dirs := []string{
		baseDir,
		binDir,
		libDir,
		staticDir,
		filepath.Join(staticDir, "alerts"),
		filepath.Join(staticDir, "chat", "everyone"),
		filepath.Join(staticDir, "chat", "subscribers"),
		filepath.Join(staticDir, "chat", "vips"),
		filepath.Join(staticDir, "chat", "owner"),
		filepath.Join(staticDir, "chat", "announcements"),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
	}
	for _, dir := range []string{etcDir, varDir} {
		if err := os.MkdirAll(dir, 0750); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
		_ = os.Chmod(dir, 0750)
	}

	backendSrc := filepath.Join(opts.SourceDir, "VLX_ChatBridge")
	backendDst := filepath.Join(binDir, "VLX_ChatBridge")
	if !isSameFile(backendSrc, backendDst) {
		if err := copyFile(backendSrc, backendDst, 0755); err != nil {
			return fmt.Errorf("copy backend binary: %w", err)
		}
		fmt.Println("Installed binary:", backendDst)
	}

	frontendInstalled := false
	frontendSrc := filepath.Join(opts.SourceDir, "VLX_ChatBridge_frontend")
	if _, err := os.Stat(frontendSrc); err == nil {
		frontendDst := filepath.Join(binDir, "VLX_ChatBridge_frontend")
		if isSameFile(frontendSrc, frontendDst) {
			frontendInstalled = true
		} else if err := copyFile(frontendSrc, frontendDst, 0755); err != nil {
			fmt.Printf("Warning: failed to copy frontend binary: %v\n", err)
		} else {
			fmt.Println("Installed binary:", frontendDst)
			frontendInstalled = true
		}
	}

	// Bundle libdave.so by inspecting the VLX_ChatBridge binary (not ./deploy!)
	installLibDave(backendSrc, libDir)

	installStaticAssets(filepath.Dir(opts.SourceDir), opts.SourceDir, staticDir)
	handleConfigurationFiles(opts.SourceDir, etcDir)

	chosenUser := existingUser
	if chosenUser == "" {
		if opts.AutoYes {
			chosenUser = ensureUserNonInteractive("chatbridge")
		} else {
			chosenUser = promptAndManageUser()
		}
	} else {
		fmt.Printf("Preserving existing service user: %s\n", chosenUser)
	}

	finalizeInstallation(etcDir, baseDir, opts.SystemdDir, chosenUser, frontendInstalled)

	fmt.Println("\n--- Post-Deploy Verification ---")
	postFindings := RunDoctor(opts, chosenUser, true)
	postErrors, _ := printFindings(postFindings)
	if postErrors > 0 {
		return fmt.Errorf("post-deploy verification found %d error(s)", postErrors)
	}

	if opts.NoStart {
		fmt.Println("\nSkipping service start (--no-start).")
		return nil
	}

	var toStart []string
	if isUpdate && len(wasActive) > 0 {
		if wasActive["chatbridge.service"] {
			toStart = append(toStart, "chatbridge.service")
		}
		if frontendInstalled && wasActive["chatbridge-frontend.service"] {
			toStart = append(toStart, "chatbridge-frontend.service")
		}
	} else {
		toStart = append(toStart, "chatbridge.service")
		if frontendInstalled {
			toStart = append(toStart, "chatbridge-frontend.service")
		}
	}

	if len(toStart) > 0 {
		fmt.Println("\n--- Starting Services ---")
		healthURL := ""
		if cfg, err := config.LoadConfig(filepath.Join(etcDir, "chatbridge.settings")); err == nil && bool(cfg.ControlAPI.Enable) {
			bind := cfg.ControlAPI.BindAddr
			if bind == "" || bind == "0.0.0.0" {
				bind = "127.0.0.1"
			} else if bind == "::" {
				bind = "::1"
			}
			port := cfg.ControlAPI.Port
			if port == "" {
				port = "8760"
			}
			healthURL = fmt.Sprintf("http://%s/health", net.JoinHostPort(bind, port))
		}
		if err := startAndVerifyServices(toStart, healthURL); err != nil {
			return err
		}
	}

	fmt.Printf("\nVLX_ChatBridge %s completed successfully!\n", modeLabel)
	return nil
}

func ensureUserNonInteractive(username string) string {
	if err := exec.Command("id", "-u", username).Run(); err != nil {
		_ = exec.Command("useradd", "-r", "-m", "-s", "/bin/bash", username).Run()
	}
	return username
}
