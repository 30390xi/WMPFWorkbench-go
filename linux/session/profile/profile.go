// Package profile is the per-user directory everything of this account lives
// in when no path is given: credentials, the runtime's root and its work files.
package profile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Env names the variable that replaces the default directory ~/.wmpf-lab.
const Env = "WMPF_PROFILE"

// Dir returns the profile directory and makes sure it exists, readable by its
// owner only.
func Dir() (string, error) {
	dir := strings.TrimSpace(os.Getenv(Env))
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".wmpf-lab")
	}
	if !filepath.IsAbs(dir) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		dir = abs
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil && !errors.Is(err, os.ErrPermission) {
		return "", err
	}
	return dir, nil
}

// Path returns the path of parts below the profile directory.
func Path(parts ...string) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{dir}, parts...)...), nil
}

// DirPath returns a directory below the profile directory and creates it
// with mode 0700 when it is missing.
func DirPath(parts ...string) (string, error) {
	dir, err := Path(parts...)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Resolve returns explicit when it names a path, otherwise the directory parts
// below the profile directory. An explicit directory and the default are
// created with mode 0700 when missing.
func Resolve(explicit string, parts ...string) (string, error) {
	if explicit != "" {
		if err := os.MkdirAll(explicit, 0o700); err != nil {
			return "", err
		}
		return explicit, nil
	}
	return DirPath(parts...)
}
