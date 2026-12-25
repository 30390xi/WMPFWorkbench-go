package catalog

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"wmpf-lab/session/launch"
)

const (
	wxapkgEncryptedMagic = "V1MMWX"
	wxapkgPlainFirstMark = 0xBE
	wxapkgPlainLastMark  = 0xED
	wxapkgHeaderSize     = 14
	maxIndexedPackages   = 60
	maxNameCandidates    = 400
)

var (
	cacheNamePattern = regexp.MustCompile(`^([0-9a-f]{32})-(\d+)-(.+)\.cachedata$`)
	chinesePattern   = regexp.MustCompile(`[\x{4e00}-\x{9fa5}]{2,24}`)
	nameKeyList      = []string{"app_name", "nickname", "title", "appName", "name", "username"}
	nameKeyPatterns  = compileNameKeyPatterns(nameKeyList)
)

func compileNameKeyPatterns(keys []string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(keys))
	for i, k := range keys {
		out[i] = regexp.MustCompile(`"` + k + `"\s*:\s*"([^"\r\n]{1,240})"`)
	}
	return out
}

type appletDir struct {
	Label string
	UID   string
	Path  string
}

func (a appletDir) source() string {
	short := a.UID
	if len(short) > 12 {
		short = short[:12]
	}
	return a.Label + "/" + short
}

// PlaintextItem describes one readable plaintext file under applet/local/<appid>.
type PlaintextItem struct {
	Source string `json:"source"`
	Rel    string `json:"rel"`
	Bytes  int64  `json:"bytes"`
	Path   string `json:"path"`
}

// PlaintextMaterials summarizes local plaintext files and shared base libraries.
type PlaintextMaterials struct {
	AppID          string          `json:"appid"`
	PlaintextFiles int             `json:"plaintext_files"`
	Items          []PlaintextItem `json:"items"`
	BaseLibrary    []Library       `json:"base_library"`
	PublicLibs     []PublicLib     `json:"public_libs"`
}

// Local manages the offline local catalog index stored at <WorkDir>/catalog/index.json.
type Local struct {
	Roots   []Root
	WorkDir string
	mu      sync.Mutex
}

// NewLocal constructs a Local index scanning roots and persisting into workDir.
func NewLocal(roots []Root, workDir string) *Local {
	return &Local{
		Roots:   normalizeRoots(roots),
		WorkDir: workDir,
	}
}

// IndexPath returns the on-disk path of the persisted JSON index.
func (l *Local) IndexPath() string {
	if strings.TrimSpace(l.WorkDir) == "" {
		return ""
	}
	return filepath.Join(l.WorkDir, "catalog", "index.json")
}

func normalizeRoots(roots []Root) []Root {
	out := make([]Root, 0, len(roots))
	seen := make(map[string]bool, len(roots))
	for _, r := range roots {
		p := strings.TrimSpace(r.Path)
		if p == "" {
			continue
		}
		clean, err := filepath.Abs(p)
		if err != nil {
			clean = filepath.Clean(p)
		}
		if seen[clean] {
			continue
		}
		seen[clean] = true
		label := strings.TrimSpace(r.Label)
		if label == "" {
			label = filepath.Base(clean)
			if label == "" || label == "." || label == string(filepath.Separator) {
				label = "root"
			}
		}
		out = append(out, Root{Label: label, Path: clean})
	}
	return out
}

func (l *Local) discoverApplets() ([]appletDir, error) {
	out := []appletDir{}
	for _, r := range normalizeRoots(l.Roots) {
		usersDir := filepath.Join(r.Path, "users")
		entries, err := os.ReadDir(usersDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			appletPath := filepath.Join(usersDir, e.Name(), "applet")
			if st, err := os.Stat(appletPath); err == nil && st.IsDir() {
				out = append(out, appletDir{Label: r.Label, UID: e.Name(), Path: appletPath})
			}
		}
	}
	return out, nil
}

// Rebuild rescans all configured roots and writes a fresh index snapshot to
// <WorkDir>/catalog/index.json. Previously recorded metadata (first_seen,
// last_used, listing_state, known names) is preserved only for apps still
// present on disk; deleted apps are dropped.
func (l *Local) Rebuild(ctx context.Context) (Index, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rebuildLocked(ctx, l.readExistingLocked())
}

func (l *Local) readExistingLocked() map[string]IndexedApp {
	prev := map[string]IndexedApp{}
	p := l.IndexPath()
	if p == "" {
		return prev
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return prev
	}
	var idx Index
	if json.Unmarshal(raw, &idx) != nil || !slices.Equal(idx.Roots, l.Roots) {
		return prev
	}
	for _, a := range idx.Apps {
		prev[a.AppID] = a
	}
	return prev
}

func (l *Local) rebuildLocked(ctx context.Context, prevByID map[string]IndexedApp) (Index, error) {
	roots := normalizeRoots(l.Roots)
	idx := Index{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Roots:       roots,
		Sources:     [][2]string{},
		Apps:        []IndexedApp{},
		PublicLibs:  []PublicLib{},
		BaseLibs:    map[string][]Library{},
	}
	dirs, err := l.discoverApplets()
	if err != nil {
		return idx, err
	}
	for _, d := range dirs {
		idx.Sources = append(idx.Sources, [2]string{d.Label, d.UID})
	}

	appIDs := map[string]bool{}
	for _, d := range dirs {
		for _, kind := range []string{"packages", "local"} {
			entries, err := os.ReadDir(filepath.Join(d.Path, kind))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return idx, err
			}
			for _, e := range entries {
				if e.IsDir() && ValidAppID(e.Name()) {
					appIDs[e.Name()] = true
				}
			}
		}
	}

	for id := range appIDs {
		if err := ctx.Err(); err != nil {
			return idx, err
		}
		var prev *IndexedApp
		if existing, ok := prevByID[id]; ok {
			copyPrev := existing
			prev = &copyPrev
		}
		a, found, err := scanApp(ctx, dirs, id, prev)
		if err != nil {
			return idx, err
		}
		if found {
			idx.Apps = append(idx.Apps, a)
		}
	}

	sortIndexedApps(idx.Apps)
	idx.AppCount = len(idx.Apps)

	pubLibs, err := scanPublicLibs(ctx, dirs)
	if err != nil {
		return idx, err
	}
	idx.PublicLibs = pubLibs

	baseLibs, err := scanBaseLibs(ctx, dirs)
	if err != nil {
		return idx, err
	}
	for _, lib := range baseLibs {
		idx.BaseLibs[lib.Source] = append(idx.BaseLibs[lib.Source], lib)
	}

	if err := l.saveLocked(idx); err != nil {
		return idx, err
	}
	return idx, nil
}

// Load reads <WorkDir>/catalog/index.json, rebuilding automatically if the file
// does not yet exist.
func (l *Local) Load(ctx context.Context) (Index, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loadLocked(ctx)
}

func (l *Local) loadLocked(ctx context.Context) (Index, error) {
	p := l.IndexPath()
	if p == "" {
		return l.rebuildLocked(ctx, nil)
	}
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return l.rebuildLocked(ctx, nil)
	}
	if err != nil {
		return Index{}, err
	}
	var idx Index
	if err := json.Unmarshal(raw, &idx); err != nil {
		return Index{}, err
	}
	// A shared work directory may still contain another profile's snapshot.
	if !slices.Equal(idx.Roots, l.Roots) {
		return l.rebuildLocked(ctx, nil)
	}
	if idx.Apps == nil {
		idx.Apps = []IndexedApp{}
	}
	if idx.PublicLibs == nil {
		idx.PublicLibs = []PublicLib{}
	}
	if idx.BaseLibs == nil {
		idx.BaseLibs = map[string][]Library{}
	}
	if idx.Sources == nil {
		idx.Sources = [][2]string{}
	}
	return idx, nil
}

func (l *Local) saveLocked(idx Index) error {
	p := l.IndexPath()
	if p == "" {
		return nil
	}
	encoded, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p, append(encoded, '\n'))
}

// UpdateApp incrementally rescans one appID across all roots and updates
// <WorkDir>/catalog/index.json without rebuilding every other app. If appID is
// no longer present on disk, it is removed from the index and (nil, nil) is
// returned.
func (l *Local) UpdateApp(ctx context.Context, appID string) (*IndexedApp, error) {
	return l.updateApp(ctx, appID, "", "")
}

// RecordLaunch attaches the native main window's name only to a locally
// present app. The same index lock covers scanning and saving the name.
func (l *Local) RecordLaunch(ctx context.Context, appID, name, state string) error {
	app, err := l.updateApp(ctx, appID, name, state)
	if err == nil && app == nil {
		return errors.New("launched applet is absent from the local profile")
	}
	return err
}

func (l *Local) updateApp(ctx context.Context, appID, name, state string) (*IndexedApp, error) {
	if !ValidAppID(appID) {
		return nil, errors.New("appid 必须是 wx+16位小写十六进制")
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	idx, err := l.loadLocked(ctx)
	if err != nil {
		return nil, err
	}
	dirs, err := l.discoverApplets()
	if err != nil {
		return nil, err
	}
	var prev *IndexedApp
	pos := -1
	for i := range idx.Apps {
		if idx.Apps[i].AppID == appID {
			copyPrev := idx.Apps[i]
			prev = &copyPrev
			pos = i
			break
		}
	}
	updated, found, err := scanApp(ctx, dirs, appID, prev)
	if err != nil {
		return nil, err
	}
	if !found {
		if pos >= 0 {
			idx.Apps = append(idx.Apps[:pos], idx.Apps[pos+1:]...)
			idx.AppCount = len(idx.Apps)
			idx.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
			if err := l.saveLocked(idx); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	if name != "" && (updated.NameSource == "native_window" || !launchNameSource(updated.NameSource)) {
		updated.Name = &name
		updated.NameSource = "native_window"
		updated.Names = appendUniqueSorted(updated.Names, name)
	}
	if state == "listed" || state == "unlisted" {
		listed := state == "listed"
		if updated.ListingState != state {
			updated.ListingReason = ""
		}
		updated.ListingState, updated.Listed = state, &listed
	}
	if pos >= 0 {
		idx.Apps[pos] = updated
	} else {
		idx.Apps = append(idx.Apps, updated)
	}
	sortIndexedApps(idx.Apps)
	idx.AppCount = len(idx.Apps)
	idx.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	if err := l.saveLocked(idx); err != nil {
		return nil, err
	}
	return &updated, nil
}

// RecordListing incrementally enriches an already-indexed app with its known
// YingYongBao listing state, name, and game_type so later offline queries can
// see them. It is a no-op if the app is not present in the local index.
func (l *Local) RecordListing(ctx context.Context, listing launch.Listing) error {
	if !ValidAppID(listing.AppID) || listing.State == "" || listing.State == "invalid" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	idx, err := l.loadLocked(ctx)
	if err != nil {
		return err
	}
	pos := -1
	for i := range idx.Apps {
		if idx.Apps[i].AppID == listing.AppID {
			pos = i
			break
		}
	}
	if pos < 0 {
		return nil
	}
	a := &idx.Apps[pos]
	a.ListingState = listing.State
	a.ListingReason = listing.Reason
	listed := listing.Listed
	a.Listed = &listed
	if listing.GameType > 0 {
		a.GameType = listing.GameType
	}
	if name := strings.TrimSpace(listing.AppName); name != "" {
		a.Names = appendUniqueSorted(a.Names, name)
		if a.Name == nil || a.NameSource == "" || a.NameSource == "not_found" || a.NameSource == "yyb_detail" {
			nameCopy := name
			a.Name = &nameCopy
			a.NameSource = "yyb_detail"
		}
	}
	return l.saveLocked(idx)
}

// Remove deletes appID from <WorkDir>/catalog/index.json and reports whether an
// entry was removed.
func (l *Local) Remove(ctx context.Context, appID string) (bool, error) {
	if !ValidAppID(appID) {
		return false, errors.New("appid 必须是 wx+16位小写十六进制")
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	idx, err := l.loadLocked(ctx)
	if err != nil {
		return false, err
	}
	for i := range idx.Apps {
		if idx.Apps[i].AppID == appID {
			idx.Apps = append(idx.Apps[:i], idx.Apps[i+1:]...)
			idx.AppCount = len(idx.Apps)
			idx.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
			return true, l.saveLocked(idx)
		}
	}
	return false, nil
}

// Search queries the local index offline without touching the network.
func (l *Local) Search(ctx context.Context, keyword string, limit int) ([]IndexedApp, error) {
	if limit < 1 {
		limit = 30
	}
	idx, err := l.Load(ctx)
	if err != nil {
		return nil, err
	}
	kw := strings.ToLower(strings.TrimSpace(keyword))
	out := []IndexedApp{}
	for _, a := range idx.Apps {
		name := ""
		if a.Name != nil {
			name = *a.Name
		}
		hay := strings.ToLower(strings.Join([]string{
			a.AppID,
			name,
			strings.Join(a.Names, " "),
			strings.Join(a.Versions, " "),
			strings.Join(a.SubpackageFiles, " "),
			strings.Join(a.Sources, " "),
			a.ListingState,
		}, " "))
		if kw == "" || strings.Contains(hay, kw) {
			out = append(out, a)
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func launchNameSource(source string) bool {
	return source == "yyb_detail" || source == "native_window" ||
		strings.HasPrefix(source, "json_key:app_name:") || strings.HasPrefix(source, "json_key:appName:")
}

var errLocalNameMissing = errors.New("本机索引未找到匹配的小程序全名，请指定 AppID 或重建索引")

// ResolveLaunchName uses only current app names. Search also matches old
// aliases, filenames and page titles, which cannot identify a launch target.
func (l *Local) ResolveLaunchName(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("请输入小程序全名或 AppID")
	}
	idx, err := l.Load(ctx)
	if err != nil {
		return "", err
	}
	var id string
	for i := range idx.Apps {
		a := &idx.Apps[i]
		if a.Name == nil || strings.TrimSpace(*a.Name) != name {
			continue
		}
		if !launchNameSource(a.NameSource) {
			continue
		}
		if !ValidAppID(a.AppID) {
			return "", errors.New("本机索引的 AppID 无效，请重建索引")
		}
		if id != "" && id != a.AppID {
			return "", errors.New("本机索引中有多个同名小程序，请指定 AppID")
		}
		id = a.AppID
	}
	if id == "" {
		return "", errLocalNameMissing
	}
	return id, nil
}

// Get returns a copy of the indexed entry for appID, or (nil, nil) if absent.
func (l *Local) Get(ctx context.Context, appID string) (*IndexedApp, error) {
	idx, err := l.Load(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range idx.Apps {
		if a.AppID == appID {
			copyApp := a
			return &copyApp, nil
		}
	}
	return nil, nil
}

// Stats returns summary counts for the local index.
func (l *Local) Stats(ctx context.Context) (map[string]any, error) {
	idx, err := l.Load(ctx)
	if err != nil {
		return nil, err
	}
	return statsFromIndex(idx, l.IndexPath()), nil
}

func statsFromIndex(idx Index, indexPath string) map[string]any {
	named, withPkgs, totalPkgs := 0, 0, 0
	var totalBytes int64
	for _, a := range idx.Apps {
		if a.Name != nil {
			named++
		}
		if a.PackageCount > 0 {
			withPkgs++
		}
		totalPkgs += a.PackageCount
		totalBytes += a.PkgBytes
	}
	baseLibCount := 0
	for _, libs := range idx.BaseLibs {
		baseLibCount += len(libs)
	}
	rootPaths := make([]string, 0, len(idx.Roots))
	for _, r := range idx.Roots {
		rootPaths = append(rootPaths, r.Path)
	}
	out := map[string]any{
		"app_count":        idx.AppCount,
		"named":            named,
		"with_packages":    withPkgs,
		"total_packages":   totalPkgs,
		"total_pkg_bytes":  totalBytes,
		"public_lib_count": len(idx.PublicLibs),
		"base_lib_count":   baseLibCount,
		"sources":          idx.Sources,
		"roots":            rootPaths,
		"generated_at":     idx.GeneratedAt,
	}
	if indexPath != "" {
		out["index_path"] = indexPath
		out["json"] = indexPath
	}
	return out
}

// Browse pages through indexed apps. If appID is non-empty, only that entry is
// returned.
func (l *Local) Browse(ctx context.Context, offset, limit int, appID string) (map[string]any, error) {
	if limit < 1 || limit > 200 || offset < 0 {
		return nil, errors.New("invalid pagination")
	}
	idx, err := l.Load(ctx)
	if err != nil {
		return nil, err
	}
	apps := idx.Apps
	if appID = strings.TrimSpace(appID); appID != "" {
		if !ValidAppID(appID) {
			return nil, errors.New("appid 必须是 wx+16位小写十六进制")
		}
		filtered := []IndexedApp{}
		for _, a := range apps {
			if a.AppID == appID {
				filtered = append(filtered, a)
			}
		}
		apps = filtered
	}
	start := min(offset, len(apps))
	end := min(offset+limit, len(apps))
	return map[string]any{
		"total":  len(apps),
		"offset": offset,
		"limit":  limit,
		"items":  apps[start:end],
	}, nil
}

// Packages lists discovered packages per app (or for a single appID when
// non-empty) together with discovered publicLib packages.
func (l *Local) Packages(ctx context.Context, appID string) (map[string]any, error) {
	idx, err := l.Load(ctx)
	if err != nil {
		return nil, err
	}
	appID = strings.TrimSpace(appID)
	if appID != "" && !ValidAppID(appID) {
		return nil, errors.New("appid 必须是 wx+16位小写十六进制")
	}

	targetIDs := []string{}
	if appID != "" {
		targetIDs = append(targetIDs, appID)
	} else {
		for _, a := range idx.Apps {
			targetIDs = append(targetIDs, a.AppID)
		}
	}

	per := map[string]any{}
	count := 0
	var totalBytes int64
	for _, id := range targetIDs {
		rows, err := l.ListPackages(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			continue
		}
		var appBytes int64
		files := []string{}
		versions := []string{}
		mainN, subN, pluginN := 0, 0, 0
		allEnc := true
		for _, r := range rows {
			appBytes += r.Bytes
			allEnc = allEnc && r.Encrypted
			files = appendUniqueSorted(files, r.File)
			versions = appendUniqueSorted(versions, r.Version)
			switch r.Kind {
			case "main":
				mainN++
			case "plugin":
				pluginN++
			case "subpackage":
				subN++
			}
		}
		per[id] = map[string]any{
			"n":             len(rows),
			"bytes":         appBytes,
			"all_encrypted": allEnc,
			"versions":      versions,
			"files":         files,
			"main_count":    mainN,
			"sub_count":     subN,
			"plugin_count":  pluginN,
			"packages":      rows,
		}
		count += len(rows)
		totalBytes += appBytes
	}
	return map[string]any{
		"apps_with_packages": len(per),
		"total_packages":     count,
		"total_bytes":        totalBytes,
		"per_app":            per,
		"public_libs":        idx.PublicLibs,
	}, nil
}

// ListPackages scans all configured roots for .wxapkg files belonging to appID.
func (l *Local) ListPackages(ctx context.Context, appID string) ([]Package, error) {
	if !ValidAppID(appID) {
		return nil, errors.New("appid 必须是 wx+16位小写十六进制")
	}
	dirs, err := l.discoverApplets()
	if err != nil {
		return nil, err
	}
	return listPackagesInDirs(ctx, dirs, appID)
}

// CollectPlaintext inventories readable text files under applet/local/<appID>
// plus shared codecache and publicLib libraries across all roots.
func (l *Local) CollectPlaintext(ctx context.Context, appID string) (PlaintextMaterials, error) {
	m := PlaintextMaterials{
		AppID:       appID,
		Items:       []PlaintextItem{},
		BaseLibrary: []Library{},
		PublicLibs:  []PublicLib{},
	}
	if !ValidAppID(appID) {
		return m, errors.New("appid 必须是 wx+16位小写十六进制")
	}
	dirs, err := l.discoverApplets()
	if err != nil {
		return m, err
	}
	for _, d := range dirs {
		base := filepath.Join(d.Path, "local", appID)
		err := filepath.WalkDir(base, func(path string, e fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !e.Type().IsRegular() {
				return nil
			}
			st, err := e.Info()
			if err != nil || st.Size() == 0 || st.Size() > 8<<20 {
				return nil
			}
			head, err := readHead(path, 2048)
			if err != nil || !isTextish(head) {
				return nil
			}
			rel, _ := filepath.Rel(base, path)
			m.Items = append(m.Items, PlaintextItem{
				Source: d.source(),
				Rel:    filepath.ToSlash(rel),
				Bytes:  st.Size(),
				Path:   path,
			})
			return nil
		})
		if err != nil {
			return m, err
		}
	}
	m.PlaintextFiles = len(m.Items)
	if m.BaseLibrary, err = scanBaseLibs(ctx, dirs); err != nil {
		return m, err
	}
	if m.PublicLibs, err = scanPublicLibs(ctx, dirs); err != nil {
		return m, err
	}
	return m, nil
}

func scanApp(ctx context.Context, dirs []appletDir, appID string, prev *IndexedApp) (IndexedApp, bool, error) {
	a := IndexedApp{
		AppID:           appID,
		Sources:         []string{},
		Packages:        []Package{},
		Versions:        []string{},
		SubpackageFiles: []string{},
		LocalGroups:     map[string]int{},
	}
	var earliest, latest time.Time
	recordTime := func(t time.Time) {
		if t.IsZero() {
			return
		}
		t = t.UTC()
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
		if latest.IsZero() || t.After(latest) {
			latest = t
		}
	}

	present := false
	for _, d := range dirs {
		if err := ctx.Err(); err != nil {
			return a, false, err
		}
		pkgDir := filepath.Join(d.Path, "packages", appID)
		localDir := filepath.Join(d.Path, "local", appID)
		hasPkg := isDir(pkgDir)
		hasLocal := isDir(localDir)
		if !hasPkg && !hasLocal {
			continue
		}
		present = true
		a.Sources = appendUniqueSorted(a.Sources, d.source())

		if hasLocal {
			candidates := 0
			err := filepath.WalkDir(localDir, func(path string, e fs.DirEntry, err error) error {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !e.Type().IsRegular() {
					return nil
				}
				st, err := e.Info()
				if err != nil {
					return nil
				}
				recordTime(st.ModTime())
				a.LocalFiles++
				a.LocalBytes += st.Size()
				rel, _ := filepath.Rel(localDir, path)
				top := strings.Split(filepath.ToSlash(rel), "/")[0]
				a.LocalGroups[top]++
				if a.Name == nil && candidates < maxNameCandidates {
					candidates++
					if name, src := mineName(path, appID); name != "" {
						nameCopy := name
						a.Name = &nameCopy
						a.NameSource = src
						a.Names = appendUniqueSorted(a.Names, name)
					}
				}
				return nil
			})
			if err != nil {
				return a, false, err
			}
		}

		if a.IconGlob == "" {
			if icons, err := os.ReadDir(filepath.Join(d.Path, "icon")); err == nil {
				for _, icon := range icons {
					if icon.Type().IsRegular() && strings.HasPrefix(icon.Name(), appID+"_") {
						a.IconGlob = filepath.Join(d.Path, "icon", icon.Name())
						break
					}
				}
			}
		}
	}

	if !present {
		return a, false, nil
	}

	pkgs, err := listPackagesInDirs(ctx, dirs, appID)
	if err != nil {
		return a, false, err
	}
	a.PackageCount = len(pkgs)
	allEnc := true
	for _, p := range pkgs {
		a.PkgBytes += p.Bytes
		allEnc = allEnc && p.Encrypted
		a.Versions = appendUniqueSorted(a.Versions, p.Version)
		a.SubpackageFiles = appendUniqueSorted(a.SubpackageFiles, p.File)
		switch p.Kind {
		case "main":
			a.MainCount++
		case "subpackage":
			a.SubpackageCount++
		case "plugin":
			a.PluginCount++
		}
		if p.ModTime != "" {
			if t, err := time.Parse(time.RFC3339, p.ModTime); err == nil {
				recordTime(t)
			}
		}
	}
	if len(pkgs) > 0 {
		a.PkgEncryptedAll = &allEnc
	}
	a.Packages = pkgs[:min(len(pkgs), maxIndexedPackages)]

	if prev != nil {
		if t, err := time.Parse(time.RFC3339, prev.FirstSeen); err == nil {
			recordTime(t)
		}
		if t, err := time.Parse(time.RFC3339, prev.LastUsed); err == nil {
			if latest.IsZero() || t.UTC().After(latest) {
				latest = t.UTC()
			}
		}
		a.ListingState = prev.ListingState
		a.ListingReason = prev.ListingReason
		if prev.Listed != nil {
			v := *prev.Listed
			a.Listed = &v
		}
		a.GameType = prev.GameType
		for _, n := range prev.Names {
			a.Names = appendUniqueSorted(a.Names, n)
		}
		if prev.Name != nil && *prev.Name != "" {
			a.Names = appendUniqueSorted(a.Names, *prev.Name)
			if a.Name == nil || (launchNameSource(prev.NameSource) && !launchNameSource(a.NameSource)) {
				nameCopy := *prev.Name
				a.Name = &nameCopy
				a.NameSource = prev.NameSource
			}
		}
	}
	if a.Name == nil {
		a.NameSource = "not_found"
	}
	if earliest.IsZero() {
		now := time.Now().UTC()
		earliest = now
		latest = now
	}
	a.FirstSeen = earliest.Format(time.RFC3339)
	a.LastUsed = latest.Format(time.RFC3339)
	return a, true, nil
}

func listPackagesInDirs(ctx context.Context, dirs []appletDir, appID string) ([]Package, error) {
	out := []Package{}
	for _, d := range dirs {
		base := filepath.Join(d.Path, "packages", appID)
		versions, err := os.ReadDir(base)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			if !v.IsDir() {
				continue
			}
			vDir := filepath.Join(base, v.Name())
			files, err := os.ReadDir(vDir)
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".wxapkg") {
					continue
				}
				fullPath := filepath.Join(vDir, f.Name())
				st, err := f.Info()
				if err != nil {
					return nil, err
				}
				format, magic, encrypted, fileCount, err := inspectWxapkg(fullPath)
				if err != nil {
					return nil, err
				}
				out = append(out, Package{
					AppID:     appID,
					Version:   v.Name(),
					File:      f.Name(),
					Kind:      classifyPackageKind(f.Name()),
					Bytes:     st.Size(),
					Format:    format,
					Magic:     magic,
					Encrypted: encrypted,
					FileCount: fileCount,
					Source:    d.source(),
					Path:      fullPath,
					ModTime:   st.ModTime().UTC().Format(time.RFC3339),
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Version != out[j].Version {
			return out[i].Version < out[j].Version
		}
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].File < out[j].File
	})
	return out, nil
}

func scanPublicLibs(ctx context.Context, dirs []appletDir) ([]PublicLib, error) {
	out := []PublicLib{}
	for _, d := range dirs {
		base := filepath.Join(d.Path, "publicLib")
		versions, err := os.ReadDir(base)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			if !v.IsDir() {
				continue
			}
			vDir := filepath.Join(base, v.Name())
			files, err := os.ReadDir(vDir)
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".wxapkg") {
					continue
				}
				fullPath := filepath.Join(vDir, f.Name())
				st, err := f.Info()
				if err != nil {
					return nil, err
				}
				format, _, encrypted, _, err := inspectWxapkg(fullPath)
				if err != nil {
					return nil, err
				}
				out = append(out, PublicLib{
					Version:   v.Name(),
					File:      f.Name(),
					Bytes:     st.Size(),
					Format:    format,
					Encrypted: encrypted,
					Source:    d.source(),
					Path:      fullPath,
					ModTime:   st.ModTime().UTC().Format(time.RFC3339),
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Version != out[j].Version {
			return out[i].Version < out[j].Version
		}
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].File < out[j].File
	})
	return out, nil
}

func scanBaseLibs(ctx context.Context, dirs []appletDir) ([]Library, error) {
	out := []Library{}
	for _, d := range dirs {
		base := filepath.Join(d.Path, "codecache")
		err := filepath.WalkDir(base, func(path string, e fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !e.Type().IsRegular() {
				return nil
			}
			m := cacheNamePattern.FindStringSubmatch(e.Name())
			if m == nil {
				return nil
			}
			name := m[3]
			padded := name + strings.Repeat("=", (4-len(name)%4)%4)
			if raw, err := base64.StdEncoding.DecodeString(padded); err == nil {
				name = strings.ToValidUTF8(string(raw), "")
			}
			st, err := e.Info()
			if err != nil {
				return err
			}
			head, err := readHead(path, 256)
			if err != nil {
				return err
			}
			out = append(out, Library{
				MD5:       m[1],
				Version:   m[2],
				RealName:  name,
				Source:    d.source(),
				Path:      path,
				Bytes:     st.Size(),
				Plaintext: isTextish(head),
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		if out[i].Version != out[j].Version {
			return out[i].Version < out[j].Version
		}
		return out[i].RealName < out[j].RealName
	})
	return out, nil
}

func classifyPackageKind(filename string) string {
	switch {
	case filename == "__APP__.wxapkg":
		return "main"
	case strings.Contains(strings.ToUpper(filename), "PLUGINCODE"):
		return "plugin"
	case strings.HasPrefix(filename, "_"):
		return "subpackage"
	default:
		return "package"
	}
}

func inspectWxapkg(path string) (format, magic string, encrypted bool, fileCount int, err error) {
	head, err := readHead(path, wxapkgHeaderSize+4)
	if err != nil {
		return "", "", false, 0, err
	}
	if len(head) >= len(wxapkgEncryptedMagic) && string(head[:len(wxapkgEncryptedMagic)]) == wxapkgEncryptedMagic {
		return "encrypted", wxapkgEncryptedMagic, true, 0, nil
	}
	if len(head) >= wxapkgHeaderSize && head[0] == wxapkgPlainFirstMark && head[13] == wxapkgPlainLastMark {
		if len(head) >= wxapkgHeaderSize+4 {
			fileCount = int(binary.BigEndian.Uint32(head[wxapkgHeaderSize : wxapkgHeaderSize+4]))
		}
		return "plain", "0xBE..0xED", false, fileCount, nil
	}
	n := min(len(head), 6)
	return "unknown", hex.EncodeToString(head[:n]), false, 0, nil
}

func readHead(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	count, err := io.ReadFull(f, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	return buf[:count], err
}

func isTextish(blob []byte) bool {
	if len(blob) == 0 {
		return false
	}
	for _, magic := range []string{"\x89PNG", "\xff\xd8", "RIFF", "GIF8", "\x00\x00\x01\x00"} {
		if strings.HasPrefix(string(blob), magic) {
			return false
		}
	}
	blob = blob[:min(len(blob), 4096)]
	good := 0
	for _, b := range blob {
		if (b >= 32 && b < 127) || b == 9 || b == 10 || b == 13 {
			good++
		}
	}
	return float64(good)/float64(len(blob)) > 0.85
}

func mineName(path, id string) (string, string) {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= 16 || st.Size() > 262144 {
		return "", ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	text := string(raw)
	if !strings.Contains(text, id) && !strings.Contains(text, "app_name") {
		return "", ""
	}
	for i, key := range nameKeyList {
		for _, m := range nameKeyPatterns[i].FindAllStringSubmatch(text, -1) {
			v := strings.TrimSpace(m[1])
			if len([]rune(v)) > 1 && len([]rune(v)) <= 60 && !strings.HasPrefix(v, "http") {
				var decoded string
				if json.Unmarshal([]byte(`"`+m[1]+`"`), &decoded) == nil {
					v = decoded
				}
				return v, "json_key:" + key + ":" + filepath.Base(path)
			}
		}
	}
	if strings.Contains(text, id) {
		best := ""
		for _, hit := range chinesePattern.FindAllString(text, -1) {
			if len([]rune(hit)) >= 3 || strings.ContainsAny(hit, "应用小") {
				if len([]rune(hit)) > len([]rune(best)) {
					best = hit
				}
			}
		}
		if best != "" {
			return best, "cjk_near_appid:" + filepath.Base(path)
		}
	}
	return "", ""
}

func sortIndexedApps(apps []IndexedApp) {
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].PkgBytes != apps[j].PkgBytes {
			return apps[i].PkgBytes > apps[j].PkgBytes
		}
		return apps[i].AppID < apps[j].AppID
	})
}

func appendUniqueSorted(slice []string, item string) []string {
	if item == "" || slices.Contains(slice, item) {
		return slice
	}
	slice = append(slice, item)
	slices.Sort(slice)
	return slice
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
