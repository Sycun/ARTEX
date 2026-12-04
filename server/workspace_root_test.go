package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureRootRealDirRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "uploads")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := ensureRootRealDir(root, "uploads", 0o755); err == nil {
		t.Fatal("a symlinked uploads directory was accepted")
	}
	if err := writeRootFile(root, "notes/a.txt", []byte("ok")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "notes", "a.txt"))
	if err != nil || string(got) != "ok" {
		t.Fatalf("write = %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "notes", "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("write escaped the workspace: %v", err)
	}
}
