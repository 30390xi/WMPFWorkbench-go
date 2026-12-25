package catalog

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wmpf-lab/session/toolkit"
)

// ProjectLauncher starts or reuses the bound project and returns a session check.
type ProjectLauncher func(context.Context, string) (func() bool, error)

// A job outlives its initiating RPC, but not the server that owns it.
func RegisterProjectExports(add toolkit.Adder, project string, local *Local, open ProjectLauncher) func() {
	e := &projectExports{project: project, dir: filepath.Join(local.WorkDir, "exports"), local: local, open: open}
	properties := `"all_packages":{"type":"boolean","default":false},"unpack":{"type":"boolean","enum":[false],"default":false}`
	description := "本地导出：复制 -project 顶层已有的 .wxapkg 构建到私有导出目录（不解包）。返回 task_id；远端下载任意小程序请用 export_mini_program。"
	if open != nil {
		properties += `,"source":{"type":"string","enum":["auto","project","runtime_profile"]},"appid":{"type":"string","pattern":"^wx[0-9a-f]{16}$"},"version":{"type":"string","minLength":1}`
		description += " Use source=runtime_profile or specify the bound project's appid to launch or reuse it and save the original runtime files. May reuse cached packages. all_packages includes only packages already present in one version."
	}
	add.Add(toolkit.Tool{Name: "export_local_project", Call: e.start,
		Description: description,
		Schema:      `{"type":"object","properties":{` + properties + `},"additionalProperties":false}`})
	add.Add(toolkit.Tool{Name: "export_local_status", Call: e.status,
		Description: "Check a local project export by task_id (default latest), list recent items newest first, or cancel an explicit task_id. On done, result.out_dir contains the exported packages. No unpacking.",
		Schema:      `{"type":"object","properties":{"action":{"type":"string","enum":["status","list","cancel"],"default":"status"},"task_id":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":20,"default":10}},"additionalProperties":false}`})
	return e.shutdown
}

type exportTask struct {
	ID       string         `json:"task_id"`
	State    string         `json:"state"`
	Phase    string         `json:"phase"`
	Created  int64          `json:"created_at"`
	Finished int64          `json:"finished_at,omitempty"`
	Elapsed  int64          `json:"elapsed_ms"`
	Bytes    int64          `json:"bytes_copied"`
	Total    int64          `json:"total_bytes"`
	Progress exportProgress `json:"progress"`
	Result   *exportResult  `json:"result,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	OK       bool           `json:"ok"`
	Source   string         `json:"source,omitempty"`
	AppID    string         `json:"appid,omitempty"`
	Version  string         `json:"version,omitempty"`
	all      bool
	started  time.Time
}

type exportProgress struct {
	Done   int    `json:"done"`
	Total  int    `json:"total"`
	Module string `json:"module"`
	Stage  string `json:"stage"`
}

type exportResult struct {
	AppID       string          `json:"appid,omitempty"`
	Version     string          `json:"version,omitempty"`
	OutDir      string          `json:"out_dir"`
	UnpackedDir string          `json:"unpacked_dir"`
	Packages    []exportPackage `json:"packages"`
}

type exportPackage struct {
	Module string `json:"module"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
}

func (t exportTask) snapshot(now time.Time) exportTask {
	if !t.started.IsZero() && t.Finished == 0 {
		t.Elapsed = now.Sub(t.started).Milliseconds()
	}
	return t
}

// At most one running task, always the last entry. Readers receive snapshots.
type projectExports struct {
	project, dir string
	local        *Local
	open         ProjectLauncher
	mu           sync.Mutex
	tasks        []exportTask
	cancel       context.CancelFunc
	done         chan struct{}
	closed       bool
}

func (e *projectExports) shutdown() {
	e.mu.Lock()
	e.closed = true
	done := e.done
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (e *projectExports) status(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Action string `json:"action"`
		ID     string `json:"task_id"`
		Limit  int    `json:"limit"`
	}
	args.Action, args.Limit = "status", 10
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	switch args.Action {
	case "list":
		if args.Limit < 1 || args.Limit > 20 {
			return nil, errors.New("limit must be between 1 and 20")
		}
		items := make([]exportTask, min(len(e.tasks), args.Limit))
		for i := range items {
			items[i] = e.tasks[len(e.tasks)-1-i].snapshot(now)
		}
		return map[string]any{"ok": true, "items": items}, nil
	case "status", "cancel":
		if args.ID == "" {
			if args.Action == "cancel" {
				return nil, errors.New("cancel requires task_id")
			}
			if len(e.tasks) > 0 {
				return e.tasks[len(e.tasks)-1].snapshot(now), nil
			}
		}
		for i := range e.tasks {
			t := &e.tasks[i]
			if t.ID != args.ID {
				continue
			}
			if args.Action == "cancel" && (t.State == "queued" || t.State == "running") {
				t.Phase, t.Progress.Stage = "正在取消", "cancelling"
				e.cancel()
			}
			return t.snapshot(now), nil
		}
		return map[string]any{"ok": false, "state": "unknown", "task_id": args.ID, "reason": "任务不存在"}, nil
	default:
		return nil, errors.New("expected status, list or cancel")
	}
}

func (e *projectExports) start(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		All     bool   `json:"all_packages"`
		Unpack  bool   `json:"unpack"`
		Source  string `json:"source"`
		AppID   string `json:"appid"`
		Version string `json:"version"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	if args.Unpack {
		return nil, errors.New("project export copies build artifacts as-is")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if args.Source == "" || args.Source == "auto" {
		args.Source = "project"
		if args.AppID != "" {
			args.Source = "runtime_profile"
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.cancel != nil {
		return nil, errors.New("export unavailable while shutting down or another export is active")
	}
	root, err := os.OpenRoot(e.project)
	if err != nil {
		return nil, err
	}
	t := exportTask{ID: rand.Text(), OK: true, State: "queued", Phase: "等待复制", Created: time.Now().Unix(),
		Source: args.Source, all: args.All, Progress: exportProgress{Stage: "queued"}}
	var files []os.FileInfo
	switch args.Source {
	case "project":
		if args.AppID != "" || args.Version != "" {
			err = errors.New("appid and version require runtime_profile")
		} else {
			files, err = projectPackages(ctx, root, args.All)
			t.setFiles(files)
		}
	case "runtime_profile":
		t.Phase = "等待启动工程"
		t.AppID, t.Version = args.AppID, args.Version
		err = e.bindProject(root, &t)
	default:
		err = errors.New("invalid export source")
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	if len(e.tasks) == 20 {
		e.tasks = e.tasks[1:]
	}
	e.tasks = append(e.tasks, t)
	job, cancel := context.WithCancel(context.Background())
	e.cancel, e.done = cancel, make(chan struct{})
	go e.run(job, root, files, &e.tasks[len(e.tasks)-1])
	return t, nil
}

func (t *exportTask) setFiles(files []os.FileInfo) {
	t.Progress.Total = len(files)
	for _, f := range files {
		t.Total += f.Size()
	}
}

func projectPackages(ctx context.Context, root *os.Root, all bool) ([]os.FileInfo, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var files []os.FileInfo
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".wxapkg") {
			continue
		}
		info, err := root.Lstat(entry.Name())
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if !all && classifyPackageKind(entry.Name()) == "main" {
			return []os.FileInfo{info}, nil
		}
		files = append(files, info)
	}
	if len(files) == 0 {
		return nil, errors.New("no .wxapkg build in the project directory")
	}
	if !all && len(files) != 1 {
		return nil, errors.New("multiple packages without __APP__.wxapkg; specify all_packages")
	}
	return files, nil
}

func (e *projectExports) run(ctx context.Context, root *os.Root, files []os.FileInfo, t *exportTask) {
	e.mu.Lock()
	t.started = time.Now()
	if ctx.Err() == nil {
		t.State, t.Phase, t.Progress.Stage = "running", "准备目录", "preparing"
	}
	e.mu.Unlock()
	dest := filepath.Join(e.dir, t.ID)
	stage := filepath.Join(e.dir, ".partial-"+t.ID)
	err := ctx.Err()
	var active func() bool
	if err == nil && t.Source == "runtime_profile" {
		project := root
		defer project.Close()
		root, files, active, err = e.runtimePackages(ctx, project, t)
	}
	if err == nil {
		err = os.MkdirAll(e.dir, 0o700)
	}
	if err == nil {
		err = os.Mkdir(stage, 0o700)
	}
	created := err == nil
	var packages []exportPackage
	if created {
		buf := make([]byte, 128*1024)
		packages = make([]exportPackage, 0, len(files))
		for _, f := range files {
			e.mu.Lock()
			err = ctx.Err()
			if err == nil {
				t.Phase, t.Progress.Stage, t.Progress.Module = "复制构建产物", "copy", f.Name()
			}
			e.mu.Unlock()
			if err != nil {
				break
			}
			err = e.copyPackage(ctx, root, f, stage, buf, t)
			if err != nil {
				if active != nil && ctx.Err() == nil {
					err = errors.New("runtime package changed or could not be copied")
				}
				break
			}
			packages = append(packages, exportPackage{Module: f.Name(), Size: f.Size(), Path: filepath.Join(dest, f.Name())})
			e.mu.Lock()
			t.Progress.Done++
			e.mu.Unlock()
		}
	}
	if root != nil {
		root.Close()
	}
	if err == nil && ctx.Err() == nil && active != nil && !active() {
		err = errors.New("project session changed during export")
	}
	// Cancellation and publishing the finished directory are mutually exclusive.
	e.mu.Lock()
	defer e.mu.Unlock()
	if err == nil && ctx.Err() == nil {
		err = os.Rename(stage, dest)
	}
	if created && (err != nil || ctx.Err() != nil) {
		if cleanupErr := os.RemoveAll(stage); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}
	switch {
	case ctx.Err() != nil && (err == nil || err == context.Canceled):
		t.State, t.Phase, t.OK = "cancelled", "已取消", false
	case err != nil:
		t.State, t.Phase, t.OK, t.Reason = "failed", "失败", false, err.Error()
	default:
		t.State, t.Phase = "done", "完成"
		t.Result = &exportResult{AppID: t.AppID, Version: t.Version, OutDir: dest, Packages: packages}
	}
	t.Progress.Stage = t.State
	now := time.Now()
	t.Elapsed, t.Finished = now.Sub(t.started).Milliseconds(), now.Unix()
	e.cancel()
	e.cancel = nil
	close(e.done)
}

func (e *projectExports) copyPackage(ctx context.Context, root *os.Root, info os.FileInfo, stage string, buf []byte, t *exportTask) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := root.Open(info.Name())
	if err != nil {
		return err
	}
	defer src.Close()
	if err := checkBuild(src, info); err != nil {
		return err
	}
	dst, err := os.OpenFile(filepath.Join(stage, info.Name()), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	for left := info.Size(); left > 0; {
		if err = ctx.Err(); err != nil {
			break
		}
		n := min(int64(len(buf)), left)
		if _, err = io.ReadFull(src, buf[:n]); err != nil {
			break
		}
		if _, err = dst.Write(buf[:n]); err != nil {
			break
		}
		left -= n
		e.mu.Lock()
		t.Bytes += n
		e.mu.Unlock()
	}
	closeErr := dst.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return checkBuild(src, info)
}

func checkBuild(src *os.File, info os.FileInfo) error {
	now, err := src.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, now) || now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		return errors.New("build changed during export")
	}
	return nil
}
