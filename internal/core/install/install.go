package install

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
)

func Run() {
	fmt.Println("Running installer...")

	// 1. Root Check
	if os.Geteuid() != 0 {
		log.Fatal("Error: The install command must be run as root (or using sudo).")
	}

	// 2. Directory Creation
	baseDir := "/opt/VLX_ChatBridge"
	binDir := filepath.Join(baseDir, "bin")
	etcDir := filepath.Join(baseDir, "etc")
	varDir := filepath.Join(baseDir, "var")
	staticDir := filepath.Join(baseDir, "static")

	dirs := []string{
		baseDir,
		binDir,
		etcDir,
		varDir,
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
			log.Fatalf("Failed to create directory %s: %v", dir, err)
		}
	}
	fmt.Println("Created installation directories in", baseDir)

	// 3. Binary Copying
	exePath, err := os.Executable()
	if err != nil {
		log.Fatalf("Failed to get executable path: %v", err)
	}

	destExePath := filepath.Join(binDir, "VLX_ChatBridge")
	if err := copyFile(exePath, destExePath, 0755); err != nil {
		log.Fatalf("Failed to copy executable to %s: %v", destExePath, err)
	}
	fmt.Println("Copied executable to", destExePath)

	// Determine frontend executable path
	exeDir := filepath.Dir(exePath)
	frontendExePath := filepath.Join(exeDir, "VLX_ChatBridge_frontend")
	if _, err := os.Stat(frontendExePath); err == nil {
		destFrontendPath := filepath.Join(binDir, "VLX_ChatBridge_frontend")
		if err := copyFile(frontendExePath, destFrontendPath, 0755); err != nil {
			log.Printf("Warning: Failed to copy frontend executable to %s: %v", destFrontendPath, err)
		} else {
			fmt.Println("Copied frontend executable to", destFrontendPath)
		}
	} else {
		log.Printf("Warning: Frontend executable not found at %s. Skipping frontend install.", frontendExePath)
	}

	// 4. Static Assets & Configuration Merging
	installStaticAssets(filepath.Dir(exeDir), exeDir, staticDir)
	handleConfigurationFiles(etcDir)

	// 5. User Prompt & Management
	chosenUser := promptAndManageUser()

	// 6. Finalize Settings & Ownership
	finalizeInstallation(etcDir, baseDir, chosenUser)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}

	return out.Sync()
}

func installStaticAssets(parentDir, exeDir, destStaticDir string) {
	candidates := []string{
		filepath.Join(parentDir, "static"),
		filepath.Join(exeDir, "static"),
		"static",
	}
	var srcStatic string
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			srcStatic = c
			break
		}
	}
	if srcStatic == "" {
		log.Println("Warning: static/ directory not found near installer binary; skipping static overlay copy.")
		return
	}

	entries, err := os.ReadDir(srcStatic)
	if err != nil {
		log.Printf("Warning: Failed to read static directory %s: %v", srcStatic, err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		srcFile := filepath.Join(srcStatic, entry.Name())
		dstFile := filepath.Join(destStaticDir, entry.Name())
		if err := copyFile(srcFile, dstFile, 0644); err != nil {
			log.Printf("Warning: Failed to copy static asset %s: %v", entry.Name(), err)
		}
	}
	fmt.Println("Installed static overlay templates to", destStaticDir)
}

// configuration merging logic
