// Package source resolves the packages a runtime has cached, decrypts them
// with the same Go wxapkg-offline worker the Windows workbench uses, and
// reports what the restored project contains.
package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"wmpf-lab/session/toolkit"
)

var appID = regexp.MustCompile(`^wx[0-9a-f]{16}$`)

// Config wires the source tools to the lab.
type Config struct {
	// Roots are wmpf_root_dir directories of the runtime. Each holds
	// users/<md5>/applet/packages/<appid>/<version>/*.wxapkg and
	// users/<md5>/applet/publicLib/<version>/publicLib.wxapkg.
	Roots []string
	// OutDir receives the tasks that do not name out_dir, under
	// wxapkg/<appid>/<version>/<source>-<task id>. Empty means the user cache.
	OutDir string
	// StateDir holds the task records under decrypt/<task id>/. Empty
	// means the user cache.
	StateDir string
	// RepoDir is the checkout root; build/wxapkg-offline is looked up there
	// when Tool is empty.
	RepoDir string
	// Tool is the compiled wxapkg-offline worker. Empty selects
	// WMPF_WXAPKG_TOOL, <RepoDir>/build/wxapkg-offline, then PATH.
	Tool string
	// ExportDir is the root export_mini_program downloads to; its
	// <appid>/<version>/project directories count as unpacked source.
	ExportDir string
	// ActiveAppID returns the appid a session shows, or "".
	ActiveAppID func(sessionID string) string
	// IndexLookup returns the local catalog row of an appid, or nil.
	IndexLookup func(appid string) any
}

// Service answers the source tools. Close stops the tasks it runs.
type Service struct {
	cfg      Config
	tool     string
	repo     string
	outDir   string
	stateDir string

	mu     sync.Mutex
	tasks  map[string]*task
	closed bool
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New validates cfg. Directories are created when a task first needs them.
func New(cfg Config) (*Service, error) {
	repo := strings.TrimSpace(cfg.RepoDir)
	if repo != "" {
		abs, err := filepath.Abs(repo)
		if err != nil {
			return nil, err
		}
		repo = abs
	}
	tool := locateTool(cfg.Tool, repo)
	for i, root := range cfg.Roots {
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, err
		}
		cfg.Roots[i] = abs
	}
	outDir, stateDir := cfg.OutDir, cfg.StateDir
	if outDir == "" || stateDir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		if outDir == "" {
			outDir = filepath.Join(cache, "wmpf-lab", "out")
		}
		if stateDir == "" {
			stateDir = filepath.Join(cache, "wmpf-lab", "source")
		}
	}
	cfg.RepoDir, cfg.Tool = repo, tool
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		cfg:      cfg,
		tool:     tool,
		repo:     repo,
		outDir:   outDir,
		stateDir: stateDir,
		tasks:    map[string]*task{},
		ctx:      ctx,
		cancel:   cancel,
	}, nil
}

// locateTool resolves the offline worker the same way the Windows workbench
// does: a built Go binary. A missing binary is reported by Start (blocked), not
// by service construction, so an MCP server without a build still starts.
func locateTool(explicit, repo string) string {
	candidates := []string{}
	if v := strings.TrimSpace(explicit); v != "" {
		candidates = append(candidates, v)
	} else if v := strings.TrimSpace(os.Getenv("WMPF_WXAPKG_TOOL")); v != "" {
		candidates = append(candidates, v)
	} else if repo != "" {
		candidates = append(candidates, filepath.Join(repo, "build", "wxapkg-offline"))
	}
	if found, err := exec.LookPath("wxapkg-offline"); err == nil {
		candidates = append(candidates, found)
	}
	if repo != "" {
		candidates = append(candidates, filepath.Join(repo, "build", "wxapkg-offline"))
	}
	for _, candidate := range candidates {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		if st, err := os.Stat(abs); err == nil && st.Mode().IsRegular() {
			return abs
		}
	}
	if len(candidates) > 0 {
		if abs, err := filepath.Abs(candidates[0]); err == nil {
			return abs
		}
		return candidates[0]
	}
	return "wxapkg-offline"
}

// Register adds decrypt_wxapkg and extract_api_surface to add, wired to cfg.
// package.resolve stays owned by catalog.ResolveTool; callers register that
// separately so the two services never add the same tool name twice. Close the
// returned Service to stop its running tasks.
func Register(add toolkit.Adder, cfg Config) (*Service, error) {
	s, err := New(cfg)
	if err != nil {
		return nil, err
	}
	add.Add(toolkit.Tool{Name: "decrypt_wxapkg", Description: decryptDesc, Schema: decryptSchema, Call: s.decrypt})
	add.Add(toolkit.Tool{Name: "extract_api_surface", Description: apiDesc, Schema: apiSchema, Call: s.apiSurface})
	return s, nil
}

// Close cancels the running tasks and waits for them to finish.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
}

func (s *Service) decrypt(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := decode(raw)
	if err != nil {
		return nil, err
	}
	taskID := strings.TrimSpace(str(args, "task_id"))
	switch action := strings.TrimSpace(str(args, "action")); action {
	case "", "start":
		started := s.Start(Options{
			AppID:   strings.TrimSpace(str(args, "appid")),
			Path:    strings.TrimSpace(str(args, "path")),
			Secret:  strings.TrimSpace(str(args, "secret")),
			Version: strings.TrimSpace(str(args, "version")),
			OutDir:  strings.TrimSpace(str(args, "out_dir")),
			Source:  str(args, "source"),
			Restore: boolean(args, "restore", true),
			Pretty:  boolean(args, "pretty", false),
			Timeout: integer(args, "timeout", 300),
		})
		if !boolean(args, "wait", false) || started["ok"] != true {
			return started, nil
		}
		waitSec := clamp(integer(args, "wait_timeout_sec", 30), 1, 90)
		deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
		id, _ := started["task_id"].(string)
		for {
			status := s.Status(id)
			if current, ok := status.(*taskStatus); ok && terminal(current.State) {
				return current, nil
			}
			if _, blocked := status.(map[string]any); blocked {
				return status, nil
			}
			if time.Now().After(deadline) {
				current := status.(*taskStatus)
				current.WaitTimedOut = true
				return current, nil
			}
			select {
			case <-ctx.Done():
				return status, nil
			case <-time.After(200 * time.Millisecond):
			}
		}
	case "status":
		return s.Status(taskID), nil
	case "list":
		return s.List(10), nil
	case "cancel":
		return s.Cancel(taskID), nil
	}
	return nil, fmt.Errorf("unsupported action %q", str(args, "action"))
}

func (s *Service) apiSurface(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := decode(raw)
	if err != nil {
		return nil, err
	}
	id := s.appIDForArgs(args)
	path := strings.TrimSpace(str(args, "path"))
	if id == "" && path == "" {
		return nil, errors.New("appid 为空且当前没有活动会话")
	}
	limit, offset := integer(args, "limit", 100), integer(args, "offset", 0)
	if limit < 1 || limit > 200 || offset < 0 {
		return nil, errors.New("limit 应为 1–200，offset 应 ≥ 0")
	}
	dir := path
	if dir == "" {
		if !appID.MatchString(id) {
			return nil, errors.New("appid 必须是 wx+16位小写十六进制")
		}
		if dir = s.NewestUnpackedDir(id); dir == "" {
			return nil, fmt.Errorf("appid %s 还没有还原源码：先调用 decrypt_wxapkg，或传 path 指向已解包目录", id)
		}
	}
	surface, err := Extract(ctx, dir, ExtractOptions{Limit: limit, Offset: offset, PageMap: boolean(args, "include_page_map", false)})
	if err != nil {
		return nil, err
	}
	surface.AppID = id
	return surface, nil
}

func (s *Service) resolve(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := decode(raw)
	if err != nil {
		return nil, err
	}
	id := s.appIDForArgs(args)
	if id == "" {
		return nil, errors.New("appid 为空且当前没有活动会话")
	}
	packages, err := s.ListPackages(ctx, id)
	if err != nil {
		return nil, err
	}
	var total int64
	all := len(packages) > 0
	versions := []*VersionRow{}
	byVersion := map[string]*VersionRow{}
	for _, p := range packages {
		total += p.Bytes
		all = all && p.Encrypted
		row := byVersion[p.Version]
		if row == nil {
			row = &VersionRow{Version: p.Version}
			byVersion[p.Version] = row
			versions = append(versions, row)
		}
		row.Bytes += p.Bytes
		row.Files++
	}
	libraries, err := s.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	packageSource := "none"
	if len(packages) > 0 {
		packageSource = packages[0].Source
	}
	return map[string]any{
		"appid":                  id,
		"indexed":                s.indexed(id),
		"packages":               packages,
		"package_source":         packageSource,
		"package_bytes":          total,
		"packages_all_encrypted": all,
		"versions":               versions,
		"base_library":           libraries,
		"source_readiness":       s.readiness(id, packages),
	}, nil
}

func (s *Service) indexed(appid string) any {
	if s.cfg.IndexLookup == nil {
		return nil
	}
	return s.cfg.IndexLookup(appid)
}

// readiness reports which source levels an appid has: L1 the cached package
// files, L2 a restored project directory.
func (s *Service) readiness(appid string, packages []Package) map[string]any {
	files := []string{}
	for _, p := range packages {
		files = append(files, p.File)
	}
	dir := s.NewestUnpackedDir(appid)
	return map[string]any{
		"l1_runtime_packages": files,
		"l2_full_export":      map[string]any{"available": dir != "", "unpacked_dir": dir},
	}
}

func (s *Service) appIDForArgs(args map[string]any) string {
	if id := strings.TrimSpace(str(args, "appid")); id != "" {
		return id
	}
	if s.cfg.ActiveAppID != nil {
		return strings.TrimSpace(s.cfg.ActiveAppID(str(args, "session_id")))
	}
	return ""
}

func decode(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var args map[string]any
	if err := decoder.Decode(&args); err != nil {
		return nil, fmt.Errorf("arguments: %w", err)
	}
	return args, nil
}

func str(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

// integer reads key, falling back to def when it is absent or not a number.
func integer(args map[string]any, key string, def int) int {
	n, ok := args[key].(json.Number)
	if !ok {
		return def
	}
	if v, err := n.Int64(); err == nil {
		return int(v)
	}
	if v, err := n.Float64(); err == nil {
		return int(v)
	}
	return def
}

func boolean(args map[string]any, key string, def bool) bool {
	b, ok := args[key].(bool)
	if !ok {
		return def
	}
	return b
}

func clamp(n, lo, hi int) int {
	return max(lo, min(hi, n))
}

func expandHome(path string) string {
	if strings.HasPrefix(path, "~") && (len(path) == 1 || path[1] == filepath.Separator) {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[1:])
		}
	}
	return path
}

// resolved is path with every symlink resolved, as far as it exists.
func resolved(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return filepath.Clean(abs), nil
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

// within reports whether path is base or lies under it.
func within(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
