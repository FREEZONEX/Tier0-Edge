//go:build !windows

package localipc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestListenAndValidateSocketDir(t *testing.T) {
	t.Run("valid private dir succeeds", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "lipc-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sock := filepath.Join(dir, "t.sock")
		ln, err := Listen(sock)
		if err != nil {
			t.Fatalf("Listen failed on private dir: %v", err)
		}
		_ = ln.Close()
	})

	t.Run("symlink parent dir rejected", func(t *testing.T) {
		base := t.TempDir()
		realDir := filepath.Join(base, "real")
		if err := os.Mkdir(realDir, 0700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if err := ValidateSocketDir(linkDir); err == nil {
			t.Fatal("expected symlink dir rejected by ValidateSocketDir")
		}
		if ln, err := Listen(filepath.Join(linkDir, "test.sock")); err == nil {
			_ = ln.Close()
			t.Fatal("expected Listen to reject symlink parent dir")
		}
	})

	t.Run("group or world writable parent dir rejected", func(t *testing.T) {
		for _, mode := range []os.FileMode{0770, 0775, 0757, 0777} {
			dir := filepath.Join(t.TempDir(), "open")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			if err := ValidateSocketDir(dir); err == nil {
				t.Fatalf("expected mode %#o dir rejected", mode)
			}
			if ln, err := Listen(filepath.Join(dir, "test.sock")); err == nil {
				_ = ln.Close()
				t.Fatalf("expected Listen to reject mode %#o parent dir", mode)
			}
		}
	})
}
