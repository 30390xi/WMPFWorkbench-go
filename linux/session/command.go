//go:build unix

package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// writeCommand stores a host command where the host process picks it up. The
// sequence number orders commands; the request id correlates the host's answer.
// The file appears whole: it is written under a temporary name and renamed.
func writeCommand(dir string, seq uint64, req string, lines ...string) (string, error) {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	name := filepath.Join(dir, fmt.Sprintf("%06d-%s.cmd", seq, req))
	_, err = tmp.WriteString(strings.Join(lines, "\n") + "\n")
	if err == nil {
		err = tmp.Chmod(0o600)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), name)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return name, nil
}
