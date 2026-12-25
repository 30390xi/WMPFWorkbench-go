// Package bundle embeds the Linux helper binaries so wmpf-mcp and
// wmpf-login ship as self-contained executables. The helpers are released
// under <profile>/bin/versions/<hash>/ on first start; versioned paths mean a
// running sidecar or host is never overwritten in place.
package bundle

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

//go:embed bin/*
var files embed.FS

// Helper names inside bin/ and the environment variables Apply points at
// them. The names come from the reference Windows bundle and the Linux
// tool discoveries already in session.
const (
	Host          = "wmpfhost"
	WXDump        = "wx-dump"
	WXAPKGOffline = "wxapkg-offline"
	DebugLib      = "libwmpf_debug.so"
	JumpLib       = "libwmpf_jump.so"

	EnvHost          = "WMPF_HOST_PATH"
	EnvWXDump        = "WXAPKG_DUMP_EXE"
	EnvWXAPKGOffline = "WMPF_WXAPKG_TOOL"
	EnvDebugLib      = "WMPF_DEBUG_LIB"
	EnvJumpLib       = "WMPF_JUMP_LIB"
)

var helperNames = map[string]bool{
	Host:          true,
	WXDump:        true,
	WXAPKGOffline: true,
	DebugLib:      true,
	JumpLib:       true,
}

// Ensure writes the embedded helpers under <dataDir>/bin/versions/<version>
// and returns their paths. A build without embedded helpers returns an empty
// map and no error.
func Ensure(dataDir string) (map[string]string, error) {
	entries, err := files.ReadDir("bin")
	if err != nil {
		return nil, err
	}
	rawFiles := map[string][]byte{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !helperNames[name] {
			continue
		}
		raw, err := files.ReadFile("bin/" + name)
		if err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			rawFiles[name] = raw
		}
	}
	return ensureVersionedBundle(dataDir, rawFiles)
}

// Install releases the embedded helpers below profileDir and points the
// environment at them when the caller has not set those overrides itself.
func Install(profileDir string) (map[string]string, error) {
	if strings.TrimSpace(profileDir) == "" {
		return nil, fmt.Errorf("bundle: empty profile directory")
	}
	paths, err := Ensure(profileDir)
	if err != nil {
		return nil, err
	}
	Apply(paths)
	return paths, nil
}

// Apply sets the environment variables consumed by host discovery, the dump
// sidecar and wxapkg-offline. Explicit caller overrides win so flags and
// pre-set environment keep working. wx-search is intentionally not embedded:
// it is discovered from WMPF_WX_SEARCH, the executable directory, the profile
// bin directories or PATH.
func Apply(paths map[string]string) {
	assign := func(env, name string) {
		path := paths[name]
		if path == "" || strings.TrimSpace(os.Getenv(env)) != "" {
			return
		}
		_ = os.Setenv(env, path)
	}
	assign(EnvHost, Host)
	assign(EnvWXDump, WXDump)
	assign(EnvWXAPKGOffline, WXAPKGOffline)
	assign(EnvDebugLib, DebugLib)
	assign(EnvJumpLib, JumpLib)
}

func ensureVersionedBundle(dataDir string, rawFiles map[string][]byte) (map[string]string, error) {
	if len(rawFiles) == 0 {
		return map[string]string{}, nil
	}
	version := bundleVersion(rawFiles)
	root := filepath.Join(dataDir, "bin", "versions")
	target := filepath.Join(root, version)
	if err := os.MkdirAll(target, 0o700); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rawFiles))
	for name, raw := range rawFiles {
		dst, err := ensureVersionedFile(target, name, raw)
		if err != nil {
			return nil, fmt.Errorf("释放 %s 失败：%w", name, err)
		}
		out[name] = dst
	}
	cleanupVersions(root, version)
	return out, nil
}

func bundleVersion(rawFiles map[string][]byte) string {
	names := make([]string, 0, len(rawFiles))
	for name := range rawFiles {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		sum := sha256.Sum256(rawFiles[name])
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func ensureVersionedFile(dir, name string, raw []byte) (string, error) {
	dst := filepath.Join(dir, name)
	if current, err := os.ReadFile(dst); err == nil && bytes.Equal(current, raw) {
		return dst, nil
	}
	tmp, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		if removeErr := os.Remove(dst); removeErr != nil {
			return "", err
		}
		if err := os.Rename(tmpName, dst); err != nil {
			return "", err
		}
	}
	return dst, nil
}

// cleanupVersions removes stale version directories. An entry is managed only
// if its resolved path stays inside the resolved root (external symlinks are
// left untouched), and a version still referenced by a running process is kept
// so later child launches of that process keep working.
func cleanupVersions(root, current string) {
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type versionDir struct {
		name string
		mod  time.Time
	}
	var dirs []versionDir
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == current {
			continue
		}
		resolved, err := filepath.EvalSymlinks(filepath.Join(root, entry.Name()))
		if err != nil || !pathWithin(rootReal, resolved) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, versionDir{name: entry.Name(), mod: info.ModTime()})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	for _, dir := range dirs {
		stale := filepath.Join(root, dir.name)
		if versionInUse(stale) {
			continue
		}
		_ = os.RemoveAll(stale)
	}
}

var procRoot = "/proc"

// versionInUse reports whether a running process maps, executes, or still
// carries dir in its environment or command line. Linux lets a running file be
// unlinked, so cleanup must check before removing a version directory.
func versionInUse(dir string) bool {
	procs, err := os.ReadDir(procRoot)
	if err != nil {
		return false
	}
	prefix := filepath.Clean(dir) + string(filepath.Separator)
	needle := []byte(prefix)
	for _, proc := range procs {
		if !proc.IsDir() {
			continue
		}
		for _, name := range []string{"cmdline", "environ"} {
			if raw, err := os.ReadFile(filepath.Join(procRoot, proc.Name(), name)); err == nil && bytes.Contains(raw, needle) {
				return true
			}
		}
		if target, err := os.Readlink(filepath.Join(procRoot, proc.Name(), "exe")); err == nil {
			if filepath.Clean(target) == filepath.Clean(dir) || strings.HasPrefix(target, prefix) {
				return true
			}
		}
		if maps, err := os.ReadFile(filepath.Join(procRoot, proc.Name(), "maps")); err == nil && bytes.Contains(maps, needle) {
			return true
		}
	}
	return false
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
