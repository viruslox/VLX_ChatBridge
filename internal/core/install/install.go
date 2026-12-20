package install

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func isSameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	if errA != nil {
		return false
	}
	infoB, errB := os.Stat(b)
	if errB != nil {
		return false
	}
	return os.SameFile(infoA, infoB)
}

// copyFile atomically installs src to dst via a temporary file in dst's directory + rename.
// Atomic replacement avoids ETXTBSY when upgrading a running binary and avoids SIGBUS when
// upgrading an mmap'd shared library such as libdave.so while chatbridge.service is active.
func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	dstDir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dstDir, ".vlx-install-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func installStaticAssets(parentDir, exeDir, destStaticDir string) {
	candidates := []string{
		filepath.Join(exeDir, "static"),
		filepath.Join(parentDir, "static"),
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
	for _, obsolete := range []string{"gps_overlay.html", "gps_overlay.js"} {
		_ = os.Remove(filepath.Join(destStaticDir, obsolete))
	}
	fmt.Println("Installed static overlay templates to", destStaticDir)
}

func parseLddLibPath(lddOutput, libName string) string {
	for _, line := range strings.Split(lddOutput, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, libName) {
			continue
		}
		parts := strings.Split(line, "=>")
		if len(parts) < 2 {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(parts[1]))
		if len(fields) == 0 || fields[0] == "not" {
			continue
		}
		if filepath.IsAbs(fields[0]) {
			return fields[0]
		}
	}
	return ""
}

func exeOwnerHomeDir(exePath string) string {
	info, err := os.Stat(exePath)
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	u, err := user.LookupId(strconv.FormatUint(uint64(st.Uid), 10))
	if err != nil {
		return ""
	}
	return u.HomeDir
}

func findLibDavePath(exePath string) string {
	if out, err := exec.Command("ldd", exePath).Output(); err == nil {
		if p := parseLddLibPath(string(out), "libdave.so"); p != "" {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}

	var candidates []string
	if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" {
		if u, err := user.Lookup(sudoUser); err == nil && u.HomeDir != "" {
			candidates = append(candidates, filepath.Join(u.HomeDir, ".local", "lib", "libdave.so"))
		}
	}
	if ownerHome := exeOwnerHomeDir(exePath); ownerHome != "" {
		candidates = append(candidates, filepath.Join(ownerHome, ".local", "lib", "libdave.so"))
	}
	if homeDir, err := os.UserHomeDir(); err == nil && homeDir != "" {
		candidates = append(candidates, filepath.Join(homeDir, ".local", "lib", "libdave.so"))
	}
	candidates = append(candidates, "/usr/local/lib/libdave.so", "/usr/lib/libdave.so")

	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

func installLibDave(exePath, libDir string) {
	srcPath := findLibDavePath(exePath)
	if srcPath == "" {
		log.Println("Warning: libdave.so not found; skipping shared library bundling.")
		return
	}
	if resolved, err := filepath.EvalSymlinks(srcPath); err == nil {
		srcPath = resolved
	}

	dstPath := filepath.Join(libDir, "libdave.so")
	if isSameFile(srcPath, dstPath) {
		fmt.Println("libdave.so already in place at", dstPath)
		return
	}

	if err := copyFile(srcPath, dstPath, 0755); err != nil {
		log.Printf("Warning: Failed to copy libdave.so from %s to %s: %v", srcPath, dstPath, err)
		return
	}
	fmt.Printf("Copied libdave.so (%s) to %s\n", srcPath, dstPath)
}

// configuration merging logic
