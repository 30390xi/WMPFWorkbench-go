package source

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Applet is one user's applet directory under a runtime root.
type Applet struct {
	Label string
	Dir   string // <root>/users/<id>/applet
}

var userID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Package is one cached .wxapkg file.
type Package struct {
	AppID      string `json:"appid"`
	Version    string `json:"version"`
	File       string `json:"file"`
	Bytes      int64  `json:"bytes"`
	Magic      string `json:"magic"`
	Format     string `json:"format"` // encrypted | plain | unknown
	Encrypted  bool   `json:"encrypted"`
	Source     string `json:"source"`
	Path       string `json:"path"`
	ModifiedAt string `json:"modified_at"`
}

// VersionRow sums the cached packages of one version.
type VersionRow struct {
	Version string `json:"version"`
	Files   int    `json:"files"`
	Bytes   int64  `json:"bytes"`
}

// Library is one cached publicLib.wxapkg, the shared base library.
type Library struct {
	Version   string `json:"version"`
	File      string `json:"file"`
	Bytes     int64  `json:"bytes"`
	Magic     string `json:"magic"`
	Format    string `json:"format"`
	Encrypted bool   `json:"encrypted"`
	Source    string `json:"source"`
	Path      string `json:"path"`
}

func (s *Service) applets() ([]Applet, error) {
	var out []Applet
	for _, root := range s.cfg.Roots {
		users := filepath.Join(root, "users")
		entries, err := os.ReadDir(users)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() || !userID.MatchString(e.Name()) {
				continue
			}
			dir := filepath.Join(users, e.Name(), "applet")
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				out = append(out, Applet{Label: "runtime-profile/" + e.Name()[:12], Dir: dir})
			}
		}
	}
	return out, nil
}

// wxapkgFiles lists the .wxapkg files directly inside dir, by name.
func wxapkgFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".wxapkg") {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out, nil
}

// newer is positive when version a is newer than b: numbers first, largest
// first; a version that is not a number counts as the oldest.
func newer(a, b string) int {
	na, ea := strconv.ParseInt(a, 10, 64)
	nb, eb := strconv.ParseInt(b, 10, 64)
	if ea != nil {
		na = -1
	}
	if eb != nil {
		nb = -1
	}
	if na != nb {
		return int(na - nb)
	}
	return strings.Compare(b, a)
}

func describePackage(path, appid, version, source string) (Package, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Package{}, err
	}
	head := headOf(path, 14)
	p := Package{
		AppID:      appid,
		Version:    version,
		File:       filepath.Base(path),
		Bytes:      st.Size(),
		Source:     source,
		Path:       path,
		ModifiedAt: st.ModTime().UTC().Format(time.RFC3339),
	}
	switch {
	case bytes.HasPrefix(head, []byte("V1MMWX")):
		p.Format, p.Encrypted = "encrypted", true
	case len(head) >= 14 && head[0] == 0xBE && head[13] == 0xED:
		p.Format = "plain"
	default:
		p.Format = "unknown"
	}
	p.Magic = magicOf(head)
	return p, nil
}

func magicOf(head []byte) string {
	n := min(len(head), 6)
	printable := n > 0
	for _, b := range head[:n] {
		if b < 0x20 || b > 0x7e {
			printable = false
		}
	}
	if printable {
		return string(head[:n])
	}
	return hex.EncodeToString(head[:n])
}

func headOf(path string, n int) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, n)
	count, _ := io.ReadFull(f, buf)
	return buf[:count]
}

// ListPackages returns every cached package of appid across the roots,
// newest version first.
func (s *Service) ListPackages(ctx context.Context, appid string) ([]Package, error) {
	if !appID.MatchString(appid) {
		return nil, errors.New("appid 必须是 wx+16位小写十六进制")
	}
	applets, err := s.applets()
	if err != nil {
		return nil, err
	}
	out := []Package{}
	for _, a := range applets {
		base := filepath.Join(a.Dir, "packages", appid)
		versions, err := os.ReadDir(base)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			if !v.IsDir() {
				continue
			}
			files, err := wxapkgFiles(filepath.Join(base, v.Name()))
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				p, err := describePackage(filepath.Join(base, v.Name(), file), appid, v.Name(), a.Label)
				if err != nil {
					return nil, err
				}
				out = append(out, p)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Package) int {
		if c := newer(a.Version, b.Version); c != 0 {
			return c
		}
		if c := strings.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		return strings.Compare(a.File, b.File)
	})
	return out, nil
}

// ListLibraries returns every cached publicLib.wxapkg, newest version first.
func (s *Service) ListLibraries(ctx context.Context) ([]Library, error) {
	applets, err := s.applets()
	if err != nil {
		return nil, err
	}
	out := []Library{}
	for _, a := range applets {
		base := filepath.Join(a.Dir, "publicLib")
		versions, err := os.ReadDir(base)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !v.IsDir() {
				continue
			}
			dir := filepath.Join(base, v.Name())
			files, err := wxapkgFiles(dir)
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				p, err := describePackage(filepath.Join(dir, file), "", v.Name(), a.Label)
				if err != nil {
					return nil, err
				}
				out = append(out, Library{p.Version, p.File, p.Bytes, p.Magic, p.Format, p.Encrypted, p.Source, p.Path})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Library) int {
		if c := newer(a.Version, b.Version); c != 0 {
			return c
		}
		if c := strings.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		return strings.Compare(a.File, b.File)
	})
	return out, nil
}

// NewestUnpackedDir returns the restored project directory of appid that was
// written last: a decrypt task's output (<out>/wxapkg/<appid>/<version>/<task>)
// or export_mini_program's project (<export>/<appid>/<version>/project).
func (s *Service) NewestUnpackedDir(appid string) string {
	if !appID.MatchString(appid) {
		return ""
	}
	bases := []string{
		filepath.Join(s.outDir, "wxapkg", appid),
		filepath.Join(s.outDir, "wxapkg-export", appid),
		filepath.Join(s.cfg.ExportDir, appid),
	}
	seen := map[string]bool{}
	var newest string
	var newestTime time.Time
	consider := func(dir string) {
		if seen[dir] || !hasAppConfig(dir) {
			return
		}
		seen[dir] = true
		st, err := os.Stat(dir)
		if err != nil {
			return
		}
		if newest == "" || st.ModTime().After(newestTime) {
			newest, newestTime = dir, st.ModTime()
		}
	}
	for _, base := range bases {
		if strings.TrimSpace(base) == "" {
			continue
		}
		var walk func(dir string, depth int)
		walk = func(dir string, depth int) {
			if depth > 4 {
				return
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				child := filepath.Join(dir, e.Name())
				consider(child)
				walk(child, depth+1)
			}
		}
		walk(base, 0)
	}
	// Decrypt tasks may write to a custom out_dir outside the bases above;
	// their persisted status.json records keep the restored project directories.
	if entries, err := os.ReadDir(s.decryptDir()); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(s.decryptDir(), e.Name(), "status.json"))
			if err != nil {
				continue
			}
			var data Task
			if json.Unmarshal(raw, &data) != nil || data.AppID != appid || data.State != stateSucceeded {
				continue
			}
			for _, dir := range data.ProjectDirs {
				consider(dir)
			}
		}
	}
	return newest
}

// hasAppConfig reports whether dir is the top of a restored project: the
// compiled packages carry app-config.json, a source project carries app.json.
func hasAppConfig(dir string) bool {
	for _, name := range []string{"app-config.json", "app.json"} {
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}
