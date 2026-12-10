package install

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseLddLibPath(t *testing.T) {
	sample := `
	linux-vdso.so.1 (0x00007fff12345000)
	libdave.so => /home/viruslox/.local/lib/libdave.so (0x00007f1234560000)
	libopus.so.0 => /lib/x86_64-linux-gnu/libopus.so.0 (0x00007f1234000000)
`
	got := parseLddLibPath(sample, "libdave.so")
	want := "/home/viruslox/.local/lib/libdave.so"
	if got != want {
		t.Fatalf("parseLddLibPath() = %q, want %q", got, want)
	}

	missing := `	libdave.so => not found`
	if got := parseLddLibPath(missing, "libdave.so"); got != "" {
		t.Fatalf("expected empty path for not found library, got %q", got)
	}
}

func TestInstallLibDaveCopiesAndSkipsSameFile(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	srcDir := filepath.Join(fakeHome, ".local", "lib")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	srcLib := filepath.Join(srcDir, "libdave.so")
	payload := []byte("fake-libdave-binary")
	if err := os.WriteFile(srcLib, payload, 0755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", fakeHome)
	t.Setenv("SUDO_USER", "")

	dstLibDir := filepath.Join(tmp, "opt", "lib")
	if err := os.MkdirAll(dstLibDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Pass a non-existent exePath so findLibDavePath falls back to HOME/.local/lib/libdave.so
	installLibDave(filepath.Join(tmp, "nonexistent_bin"), dstLibDir)

	dstLib := filepath.Join(dstLibDir, "libdave.so")
	got, err := os.ReadFile(dstLib)
	if err != nil {
		t.Fatalf("expected bundled libdave.so at %s: %v", dstLib, err)
	}
	if string(got) != string(payload) {
		t.Fatalf("copied content mismatch: got %q, want %q", got, payload)
	}

	// Verify copying onto itself does not truncate
	installLibDave(filepath.Join(tmp, "nonexistent_bin"), srcDir)
	afterSelf, err := os.ReadFile(srcLib)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterSelf) != string(payload) {
		t.Fatalf("self-copy corrupted file: got %q", afterSelf)
	}
}

func TestCopyFileAtomicReplacesInodeAndSetsMode(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src.so")
	dst := filepath.Join(tmp, "dst.so")

	if err := os.WriteFile(dst, []byte("old-content"), 0600); err != nil {
		t.Fatal(err)
	}
	oldInfo, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(src, []byte("new-content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, dst, 0755); err != nil {
		t.Fatalf("copyFile failed: %v", err)
	}

	newInfo, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(oldInfo, newInfo) {
		t.Fatalf("expected atomic rename to replace destination inode")
	}
	if newInfo.Mode().Perm() != 0755 {
		t.Fatalf("expected mode 0755, got %o", newInfo.Mode().Perm())
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-content" {
		t.Fatalf("content mismatch: got %q", got)
	}
}

