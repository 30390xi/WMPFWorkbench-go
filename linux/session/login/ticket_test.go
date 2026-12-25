package login

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWritePrivateReplacesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scoped", "state")
	if err := WritePrivate(path, []byte("first")); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := WritePrivate(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "new" {
		t.Fatalf("new file: %v", err)
	}
	buf := make([]byte, 5)
	if _, err := old.Read(buf); err != nil || string(buf) != "first" {
		t.Fatal("original file changed in place")
	}
	info, err := os.Stat(path)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatal("file not private")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatal("staged file left behind")
	}
}
