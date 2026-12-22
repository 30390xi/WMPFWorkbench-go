package account

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoteHomeOverride(t *testing.T) {
	t.Setenv("WXAPKG_REMOTE_HOME", filepath.Join(t.TempDir(), "remote"))
	if got := RemoteHome(); got != os.Getenv("WXAPKG_REMOTE_HOME") {
		t.Fatalf("RemoteHome=%q", got)
	}
}
