package source

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Options is one decrypt request.
type Options struct {
	// AppID is the appid the packages are cached under; the secret of a
	// V1MMWX package derives from it. With Path it only names the app.
	AppID string
	// Path is a .wxapkg file, or a directory holding them: a version
	// directory, an appid directory or any directory with .wxapkg files.
	Path string
	// Secret decrypts a package that neither its appid nor its path names
	// the secret of, such as clientlib for publicLib.
	Secret  string
	Version string
	OutDir  string
	Source  string // auto | runtime_profile
	Restore bool
	Pretty  bool
	Timeout int
}

const (
	stateQueued    = "queued"
	stateRunning   = "running"
	stateSucceeded = "succeeded"
	stateFailed    = "failed"
	stateCancelled = "cancelled"

	maxRetainedTasks = 20
	heartbeatEvery   = 250 * time.Millisecond
	heartbeatStale   = 3 * time.Second
	logCap           = 1 << 20
	summaryCap       = 256 << 10
	logTailLines     = 8
)

var (
	taskIDPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)
	unsafeLabel   = regexp.MustCompile(`[^0-9A-Za-z_.-]`)
)

// PackageResult is what became of one package in a task.
type PackageResult struct {
	File         string         `json:"file"`
	Source       string         `json:"source"`
	Input        string         `json:"input"`
	Bytes        int64          `json:"bytes"`
	Format       string         `json:"format,omitempty"`
	Magic        string         `json:"magic,omitempty"`
	FileCount    int            `json:"file_count,omitempty"`
	TotalBytes   int64          `json:"total_bytes,omitempty"`
	Written      int            `json:"written,omitempty"`
	Overwrote    int            `json:"overwrote,omitempty"`
	ExitCode     int            `json:"exit_code"`
	ByExtension  map[string]int `json:"by_extension,omitempty"`
	RestoredWXSS *RestoreCounts `json:"restored_wxss,omitempty"`
	RestoredWXML *RestoreCounts `json:"restored_wxml,omitempty"`
	Error        string         `json:"error,omitempty"`
}

// RestoreCounts is what --restore wrote back for one kind of file.
type RestoreCounts struct {
	Written  int `json:"written"`
	Imports  int `json:"imports,omitempty"`
	Unparsed int `json:"unparsed,omitempty"`
	Bound    int `json:"bound,omitempty"`
	Static   int `json:"static,omitempty"`
	Failed   int `json:"failed,omitempty"`
}

// Task is the state of one decrypt task; status.json holds it.
type Task struct {
	TaskID            string           `json:"task_id"`
	State             string           `json:"state"`
	Phase             string           `json:"phase"`
	AppID             string           `json:"appid"`
	Version           string           `json:"version,omitempty"`
	Input             string           `json:"input,omitempty"`
	SourceMode        string           `json:"source_mode"`
	PackageSources    []string         `json:"package_sources"`
	Engine            string           `json:"engine"`
	SecretOrigin      string           `json:"secret_origin"`
	OutDir            string           `json:"out_dir"`
	ProjectDirs       []string         `json:"project_dirs"`
	Restore           bool             `json:"restore"`
	Pretty            bool             `json:"pretty"`
	Timeout           int              `json:"timeout"`
	CreatedAt         float64          `json:"created_at"`
	StartedAt         *float64         `json:"started_at"`
	FinishedAt        *float64         `json:"finished_at"`
	DonePackages      int              `json:"done_packages"`
	TotalPackages     int              `json:"total_packages"`
	CurrentFile       *string          `json:"current_file"`
	Packages          []PackageResult  `json:"packages"`
	DecryptedPackages []map[string]any `json:"decrypted_packages"`
	Sources           []map[string]any `json:"sources"`
	Invalid           []string         `json:"invalid"`
	RestoredFiles     int              `json:"restored_files"`
	TotalBytes        int64            `json:"total_bytes"`
	Summary           map[string]any   `json:"summary,omitempty"`
	ExitCode          *int             `json:"exit_code"`
	PID               *int             `json:"pid"`
	Grade             string           `json:"grade"`
	OK                *bool            `json:"ok"`
	Reason            *string          `json:"reason"`
	Notes             []string         `json:"notes"`
}

// taskStatus is a task as status, and a wait that ended, return it.
type taskStatus struct {
	*Task
	StateNote    string   `json:"state_note,omitempty"`
	Interrupted  bool     `json:"interrupted"`
	ElapsedS     float64  `json:"elapsed_s"`
	ETASecs      *float64 `json:"eta_seconds"`
	ETAGrade     string   `json:"eta_grade,omitempty"`
	ETABasis     string   `json:"eta_basis,omitempty"`
	LogTail      []string `json:"log_tail"`
	LogPath      string   `json:"log_path"`
	WaitTimedOut bool     `json:"wait_timed_out,omitempty"`
}

// task is a task this service runs: its record on disk and its state.
type task struct {
	id   string
	dir  string
	mu   sync.Mutex
	data Task
}

func (t *task) change(fn func(d *Task)) {
	t.mu.Lock()
	fn(&t.data)
	raw, err := json.MarshalIndent(t.data, "", "  ")
	t.mu.Unlock()
	if err == nil {
		writeFileAtomic(filepath.Join(t.dir, "status.json"), raw)
	}
}

func (t *task) snapshot() Task {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.data
}

func (t *task) event(ev map[string]any) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(t.dir, "events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.Write(append(b, '\n'))
		f.Close()
	}
}

func (t *task) cancelPath() string    { return filepath.Join(t.dir, "cancel") }
func (t *task) heartbeatPath() string { return filepath.Join(t.dir, "heartbeat") }

func (s *Service) decryptDir() string { return filepath.Join(s.stateDir, "decrypt") }

func terminal(state string) bool {
	return state == stateSucceeded || state == stateFailed || state == stateCancelled
}

func blocked(reason string) map[string]any {
	return map[string]any{"ok": false, "grade": "blocked", "reason": reason}
}

func seconds() float64 { return float64(time.Now().UnixMilli()) / 1000 }

func writeFileAtomic(path string, raw []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return
	}
	_, err = tmp.Write(raw)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
}

// inputSource is one set of packages a task restores into one project.
type inputSource struct {
	Label    string
	Dir      string // directory of packages
	Applet   string // the runtime's applet directory they were cached in, when they were
	Version  string
	Secret   string // derived secret recorded for diagnostics
	Packages []Package
}

type inputPlan struct {
	AppID, Version       string
	Secret, SecretOrigin string
	Sources              []inputSource
	stage                string // a file input, copied into the task directory before it runs
}

// Start validates a decrypt request and runs it as a task.
func (s *Service) Start(o Options) map[string]any {
	if o.Timeout < 30 || o.Timeout > 900 {
		return blocked("timeout 应在 30–900 秒")
	}
	mode := strings.ToLower(strings.TrimSpace(o.Source))
	switch mode {
	case "":
		mode = "auto"
	case "auto", "runtime_profile":
	default:
		return blocked("source 仅支持 auto 或 runtime_profile")
	}
	plan, versions, err := s.planInput(o)
	if err != nil {
		result := blocked(err.Error())
		if len(versions) > 0 {
			result["versions"] = versions
		}
		return result
	}
	const engine = "wxapkg-offline"
	if !appID.MatchString(plan.AppID) {
		return blocked("appid 必须是 wx+16位小写十六进制（解密密钥由 appid 派生）")
	}
	if st, err := os.Stat(s.tool); err != nil || !st.Mode().IsRegular() {
		return blocked(fmt.Sprintf("解密工具未编译：%s 不存在；请构建 wxapkg/killwxapkg（build/wxapkg-offline）", s.tool))
	}
	notes := []string{"仅处理本机已有的加密包副本；未触碰运行中的进程", "解密产物校验 wxapkg 头且 worker 必须正常退出", "还原产物为运行时编译后代码，不等同官方源码工程"}
	pretty := o.Pretty
	for _, src := range plan.Sources {
		for _, pkg := range src.Packages {
			if pretty && pkg.Bytes > 2<<20 {
				pretty = false
				notes = append(notes, "已自动关闭 pretty：存在大于 2MB 的脚本")
			}
		}
	}
	id, err := newTaskID()
	if err != nil {
		return blocked("无法创建任务标识")
	}
	outRoot, err := s.outputRoot(o.OutDir, plan)
	if err != nil {
		return blocked(err.Error())
	}
	dir := filepath.Join(s.decryptDir(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return blocked("无法创建任务目录")
	}
	if plan.stage != "" {
		if err := s.stage(plan, dir); err != nil {
			os.RemoveAll(dir)
			return blocked(err.Error())
		}
	}
	labels, projects := []string{}, []string{}
	for i := range plan.Sources {
		src := &plan.Sources[i]
		suffix := unsafeLabel.ReplaceAllString(src.Label, "_") + "-" + id
		project := filepath.Join(outRoot, suffix)
		if err := os.MkdirAll(project, 0o755); err != nil {
			os.RemoveAll(dir)
			return blocked("无法创建输出目录：" + err.Error())
		}
		labels = append(labels, src.Label)
		projects = append(projects, project)
	}
	t := &task{id: id, dir: dir, data: Task{
		TaskID:            id,
		State:             stateQueued,
		Phase:             "preparing",
		AppID:             plan.AppID,
		Version:           plan.Version,
		Input:             o.Path,
		SourceMode:        mode,
		PackageSources:    labels,
		Engine:            engine,
		SecretOrigin:      plan.SecretOrigin,
		OutDir:            outRoot,
		ProjectDirs:       projects,
		Restore:           o.Restore,
		Pretty:            pretty,
		Timeout:           o.Timeout,
		CreatedAt:         seconds(),
		TotalPackages:     countPackages(plan),
		Packages:          []PackageResult{},
		DecryptedPackages: []map[string]any{},
		Sources:           []map[string]any{},
		Invalid:           []string{},
		Grade:             "probable",
		Notes:             notes,
	}}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		os.RemoveAll(dir)
		return blocked("任务服务已关闭")
	}
	t.change(func(*Task) {})
	s.tasks[id] = t
	s.pruneLocked()
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		s.run(t, plan, engine)
	}()
	out := t.snapshot()
	return map[string]any{
		"grade":           "confirmed",
		"ok":              true,
		"task_id":         id,
		"state":           out.State,
		"appid":           out.AppID,
		"version":         out.Version,
		"source_mode":     out.SourceMode,
		"package_sources": out.PackageSources,
		"engine":          out.Engine,
		"secret_origin":   out.SecretOrigin,
		"out_dir":         out.OutDir,
		"project_dirs":    out.ProjectDirs,
		"total_packages":  out.TotalPackages,
		"restore":         out.Restore,
		"pretty":          out.Pretty,
		"notes":           out.Notes,
		"hint":            fmt.Sprintf("请调用 decrypt_wxapkg(action=\"status\", task_id=%q) 查询进度，或在 start 时直接传 wait=true 等待完成", id),
	}
}

// stage copies a file input into <dir>/input, a directory both engines take.
func (s *Service) stage(plan *inputPlan, dir string) error {
	stage := filepath.Join(dir, "input")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return errors.New("无法创建输入副本目录")
	}
	copied := filepath.Join(stage, filepath.Base(plan.stage))
	if err := copyFile(copied, plan.stage); err != nil {
		return errors.New("无法复制输入包：" + err.Error())
	}
	src := &plan.Sources[0]
	src.Dir, src.Secret, src.Packages[0].Path = stage, plan.Secret, copied
	return nil
}

func countPackages(plan *inputPlan) int {
	total := 0
	for _, src := range plan.Sources {
		total += len(src.Packages)
	}
	return total
}

func newTaskID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// planInput finds the packages a request names and the secret that opens them.
func (s *Service) planInput(o Options) (*inputPlan, []string, error) {
	if path := strings.TrimSpace(expandHome(o.Path)); path != "" {
		return s.planPath(o, path)
	}
	if !appID.MatchString(o.AppID) {
		return nil, nil, errors.New("appid 必须是 wx+16位小写十六进制（解密密钥由 appid 派生）；任意位置的包请传 path")
	}
	applets, err := s.applets()
	if err != nil {
		return nil, nil, err
	}
	type cached struct {
		applet Applet
		dir    string
	}
	found := map[string][]cached{}
	versions := []string{}
	for _, a := range applets {
		base := filepath.Join(a.Dir, "packages", o.AppID)
		entries, err := os.ReadDir(base)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(base, e.Name())
			if files, err := wxapkgFiles(dir); err != nil || len(files) == 0 {
				continue
			}
			if _, seen := found[e.Name()]; !seen {
				versions = append(versions, e.Name())
			}
			found[e.Name()] = append(found[e.Name()], cached{a, dir})
		}
	}
	slices.SortStableFunc(versions, newer)
	if len(versions) == 0 {
		return nil, nil, errors.New("本机没有该 appid 的 V1MMWX 加密包")
	}
	version := o.Version
	if version == "" {
		version = versions[0]
	}
	if !slices.Contains(versions, version) {
		return nil, versions, errors.New("指定版本不存在")
	}
	plan := &inputPlan{AppID: o.AppID, Version: version, Secret: o.AppID, SecretOrigin: "appid"}
	for _, c := range found[version] {
		src, err := listPackages(c.dir, version, c.applet.Label)
		if err != nil {
			return nil, nil, err
		}
		src.Applet = c.applet.Dir
		plan.Sources = append(plan.Sources, *src)
	}
	return plan, versions, nil
}

func (s *Service) planPath(o Options, path string) (*inputPlan, []string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("path 不存在：%s", path)
	}
	plan := &inputPlan{SecretOrigin: "argument"}
	version := strings.TrimSpace(o.Version)
	var dir string
	switch {
	case st.Mode().IsRegular():
		dir = filepath.Dir(path)
		p, err := describePackage(path, "", version, "path")
		if err != nil {
			return nil, nil, err
		}
		plan.Sources = []inputSource{{Label: "path", Dir: dir, Version: version, Packages: []Package{p}}}
		plan.stage = path
	default:
		// An applet directory: its packages/<appid> is the appid directory.
		applet := ""
		if nested := filepath.Join(path, "packages", o.AppID); appID.MatchString(o.AppID) {
			if st, err := os.Stat(nested); err == nil && st.IsDir() {
				applet, path = path, nested
			}
		}
		if files, _ := wxapkgFiles(path); len(files) == 0 {
			// An appid directory: pick one of its version directories.
			versions, err := versionDirs(path)
			if err != nil {
				return nil, nil, err
			}
			if len(versions) == 0 {
				return nil, nil, fmt.Errorf("目录中没有 .wxapkg 包：%s", path)
			}
			if version == "" {
				version = versions[0]
			}
			if !slices.Contains(versions, version) {
				return nil, versions, errors.New("指定版本不存在")
			}
			path = filepath.Join(path, version)
		}
		dir = path
		src, err := listPackages(dir, version, "path")
		if err != nil {
			return nil, nil, err
		}
		src.Applet = applet
		plan.Sources = []inputSource{*src}
	}
	// The secret: the argument, then the directory layout (packages/<appid>/<version>
	// or publicLib/<version>), then the appid argument.
	owner := filepath.Base(filepath.Dir(dir))
	switch {
	case o.Secret != "":
		plan.Secret = o.Secret
	case appID.MatchString(owner):
		plan.Secret, plan.SecretOrigin = owner, "path"
	case owner == "publicLib":
		plan.Secret, plan.SecretOrigin = "clientlib", "path"
	case appID.MatchString(o.AppID):
		plan.Secret, plan.SecretOrigin = o.AppID, "appid"
	default:
		return nil, nil, errors.New("无法确定解密密钥：传 appid（V1MMWX 包由 appid 派生），或传 secret（publicLib 为 clientlib）")
	}
	if version == "" && plan.SecretOrigin == "path" {
		version = filepath.Base(dir)
	}
	plan.Version = version
	plan.Sources[0].Version = version
	if plan.SecretOrigin != "path" {
		plan.Sources[0].Secret = plan.Secret
	}
	plan.AppID = o.AppID
	if !appID.MatchString(plan.AppID) && plan.SecretOrigin == "path" {
		plan.AppID = owner
	}
	return plan, nil, nil
}

// versionDirs lists the subdirectories of dir that hold packages, newest first.
func versionDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	versions := []string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if files, err := wxapkgFiles(filepath.Join(dir, e.Name())); err == nil && len(files) > 0 {
			versions = append(versions, e.Name())
		}
	}
	slices.SortStableFunc(versions, newer)
	return versions, nil
}

// listPackages describes the packages directly inside a version directory.
func listPackages(dir, version, label string) (*inputSource, error) {
	files, err := wxapkgFiles(dir)
	if err != nil {
		return nil, err
	}
	src := &inputSource{Label: label, Dir: dir, Version: version}
	for _, file := range files {
		p, err := describePackage(filepath.Join(dir, file), "", version, label)
		if err != nil {
			return nil, err
		}
		src.Packages = append(src.Packages, p)
	}
	return src, nil
}

// outputRoot is where a task writes, after checking it stays clear of the
// runtime profiles, the task records and the checkout.
func (s *Service) outputRoot(outDir string, plan *inputPlan) (string, error) {
	root := outDir
	if root == "" {
		name, version := plan.AppID, plan.Version
		if name == "" {
			name = "packages"
		}
		if version == "" {
			version = "unversioned"
		}
		root = filepath.Join(s.outDir, "wxapkg", name, version)
	} else {
		root = expandHome(root)
	}
	root, err := resolved(root)
	if err != nil {
		return "", err
	}
	if filepath.Dir(root) == root {
		return "", errors.New("out_dir 不能是磁盘根目录")
	}
	for _, guard := range append([]string{s.stateDir, s.cfg.RepoDir}, s.cfg.Roots...) {
		if guard == "" {
			continue
		}
		g, err := resolved(guard)
		if err != nil {
			return "", err
		}
		if g == root || within(g, root) {
			return "", fmt.Errorf("out_dir 不能覆盖运行时用户目录、任务数据目录或代码仓库：%s", root)
		}
		if within(root, g) {
			return "", fmt.Errorf("out_dir 不能包含运行时用户目录、任务数据目录或代码仓库：%s", root)
		}
	}
	return root, nil
}

func copyFile(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

// run drives one task to a terminal state.
func (s *Service) run(t *task, plan *inputPlan, engine string) {
	timeout := t.snapshot().Timeout
	ctx, cancel := context.WithTimeout(s.ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	t.change(func(d *Task) { d.State, d.StartedAt = stateRunning, new(seconds()) })
	stop := make(chan struct{})
	defer close(stop)
	go s.pulse(t, stop, cancel)
	reason := s.work(ctx, t, plan, engine)
	state := stateSucceeded
	switch {
	case reason == "":
	case cancelMarked(t.dir):
		state, reason = stateCancelled, "已取消"
	case s.ctx.Err() != nil:
		state, reason = stateFailed, "任务服务已关闭，任务中断"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		state, reason = stateFailed, fmt.Sprintf("超时（%d 秒）", timeout)
	default:
		state = stateFailed
	}
	t.change(func(d *Task) {
		d.State, d.Phase, d.FinishedAt, d.PID, d.CurrentFile = state, "done", new(seconds()), nil, nil
		ok := state == stateSucceeded
		d.OK, d.Grade = &ok, "confirmed"
		if !ok {
			d.Grade, d.Reason = "blocked", &reason
		}
	})
	os.RemoveAll(filepath.Join(t.dir, "input"))
	s.mu.Lock()
	delete(s.tasks, t.id)
	s.mu.Unlock()
}

// pulse keeps the task's heartbeat current and honors a cancel marker, so a
// cancel another process wrote is seen too.
func (s *Service) pulse(t *task, stop <-chan struct{}, cancel context.CancelFunc) {
	touch(t.heartbeatPath())
	ticker := time.NewTicker(heartbeatEvery)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if cancelMarked(t.dir) {
				cancel()
				return
			}
			touch(t.heartbeatPath())
		}
	}
}

func touch(path string) {
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Close()
		}
	}
}

func cancelMarked(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "cancel"))
	return err == nil
}

// work restores every source of the task; it returns "" when all succeeded.
func (s *Service) work(ctx context.Context, t *task, plan *inputPlan, engine string) string {
	log, err := openLog(filepath.Join(t.dir, "log.txt"))
	if err != nil {
		return "无法写入任务日志"
	}
	defer log.close()
	projects := t.snapshot().ProjectDirs
	for i := range plan.Sources {
		if ctx.Err() != nil {
			return "任务超时或已取消"
		}
		src := &plan.Sources[i]
		if err := s.runSource(ctx, t, log, src, projects[i], plan.AppID); err != nil {
			if ctx.Err() != nil {
				return "任务超时或已取消"
			}
			return err.Error()
		}
	}
	files, bytes := countFiles(projects)
	t.change(func(d *Task) { d.RestoredFiles, d.TotalBytes, d.Phase, d.CurrentFile = files, bytes, "done", nil })
	return ""
}

// runSource runs the Go wxapkg-offline worker once for a source, exactly as
// the Windows workbench does: every package is copied into a temporary input
// directory, the worker gets -id/-in/-out/-save and the optional -restore and
// -pretty switches, progress arrives as PROGRESS lines on stderr, and every
// output package must pass the 0xBE..0xED header check.
func (s *Service) runSource(ctx context.Context, t *task, log *taskLog, src *inputSource, dest, appid string) error {
	o := t.snapshot()
	input, err := os.MkdirTemp(dest, "_inputs-")
	if err != nil {
		return errors.New("无法创建输入副本目录")
	}
	defer os.RemoveAll(input)
	for _, pkg := range src.Packages {
		if err := copyFile(filepath.Join(input, pkg.File), pkg.Path); err != nil {
			return fmt.Errorf("复制输入包 %s 失败：%w", pkg.File, err)
		}
	}
	args := []string{"-id=" + appid, "-in=" + input, "-out=" + dest, "-save"}
	if o.Restore {
		args = append(args, "-restore")
	}
	if o.Pretty {
		args = append(args, "-pretty")
	}
	cmd := exec.CommandContext(ctx, s.tool, args...)
	cmd.Dir = filepath.Dir(s.tool)
	cmd.Env = append(os.Environ(), "KILLWXAPKG_PROGRESS=1")
	cmd.WaitDelay = 2 * time.Second
	baseDone := o.DonePackages
	writer := &progressWriter{t: t, log: log, baseDone: baseDone}
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	t.change(func(d *Task) { d.PID = &pid })
	waitErr := cmd.Wait()
	writer.flush()
	t.change(func(d *Task) { d.PID = nil })

	decrypted := []map[string]any{}
	invalid := []map[string]any{}
	invalidNames := []string{}
	results := make([]PackageResult, 0, len(src.Packages))
	for _, pkg := range src.Packages {
		name := pkg.File
		path := filepath.Join(dest, name)
		result := PackageResult{File: name, Source: src.Label, Input: pkg.Path, Bytes: pkg.Bytes, Format: pkg.Format}
		head := headOf(path, 14)
		if len(head) == 0 {
			invalid = append(invalid, map[string]any{"file": name, "reason": "未产出包"})
			invalidNames = append(invalidNames, name)
			result.Error = "未产出包"
		} else {
			st, statErr := os.Stat(path)
			magic := strings.ToUpper(hex.EncodeToString(head[:min(len(head), 8)]))
			if statErr == nil && len(head) >= 14 && head[0] == 0xbe && head[13] == 0xed {
				decrypted = append(decrypted, map[string]any{"file": name, "bytes": st.Size(), "magic": magic})
				result.TotalBytes = st.Size()
				if st.Size() > 0 {
					result.Magic = magic
				}
			} else {
				invalid = append(invalid, map[string]any{"file": name, "magic": magic})
				invalidNames = append(invalidNames, name)
				result.Error = "wxapkg 头校验失败"
			}
		}
		results = append(results, result)
	}
	count, total := 0, int64(0)
	filepath.WalkDir(dest, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == input {
			return filepath.SkipDir
		}
		if e.Type().IsRegular() && !strings.HasSuffix(e.Name(), ".wxapkg") {
			if st, err := e.Info(); err == nil {
				count++
				total += st.Size()
			}
		}
		return nil
	})
	exit := 0
	if waitErr != nil {
		exit = -1
		if cmd.ProcessState != nil {
			exit = cmd.ProcessState.ExitCode()
		}
	}
	ok := waitErr == nil && len(decrypted) == len(src.Packages) && len(invalid) == 0
	entry := map[string]any{
		"source": src.Label, "out_dir": dest, "packages": len(src.Packages), "ok": ok,
		"decrypted": decrypted, "invalid": invalid, "exit_code": exit,
		"restored_files": count, "total_bytes": total,
	}
	t.change(func(d *Task) {
		d.Sources = append(d.Sources, entry)
		d.DecryptedPackages = append(d.DecryptedPackages, decrypted...)
		d.Invalid = append(d.Invalid, invalidNames...)
		d.Packages = append(d.Packages, results...)
		d.RestoredFiles += count
		d.TotalBytes += total
		if done := baseDone + len(decrypted); done > d.DonePackages {
			d.DonePackages = min(d.TotalPackages, done)
		}
	})
	if waitErr != nil {
		return waitErr
	}
	if len(invalid) > 0 || len(decrypted) != len(src.Packages) {
		return errors.New("解密产物未通过 wxapkg 头校验")
	}
	return nil
}

// progressWriter relays the worker's log lines to log.txt and turns its
// PROGRESS JSON lines into task state updates, matching the Windows manager.
type progressWriter struct {
	mu       sync.Mutex
	t        *task
	log      *taskLog
	buffer   []byte
	baseDone int
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	w.buffer = append(w.buffer, p...)
	for {
		idx := bytes.IndexByte(w.buffer, '\n')
		if idx < 0 {
			break
		}
		w.line(string(w.buffer[:idx]))
		w.buffer = w.buffer[idx+1:]
	}
	if len(w.buffer) > 64<<10 {
		w.buffer = w.buffer[len(w.buffer)-(64<<10):]
	}
	return n, nil
}

func (w *progressWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buffer) > 0 {
		w.line(string(w.buffer))
		w.buffer = nil
	}
}

func (w *progressWriter) line(line string) {
	line = strings.TrimRight(line, "\r")
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	if strings.HasPrefix(trimmed, "PROGRESS ") {
		var ev map[string]any
		if json.Unmarshal([]byte(trimmed[9:]), &ev) != nil {
			return
		}
		w.t.event(ev)
		stage, _ := ev["stage"].(string)
		phases := map[string]string{"pipeline_start": "preparing", "decrypt_start": "decrypt", "decrypt_done": "decrypt", "format_start": "format", "format_done": "format", "unpack_done": "unpack", "merge_done": "merge", "restore_start": "restore", "decompile_start": "restore", "decompile_done": "restore", "parse_start": "restore", "parse_done": "restore", "pipeline_done": "done"}
		w.t.change(func(d *Task) {
			if phase := phases[stage]; phase != "" {
				d.Phase = phase
			}
			if stage == "decrypt_start" || stage == "decrypt_done" || stage == "format_start" {
				if name, ok := ev["file"].(string); ok && name != "" {
					d.CurrentFile = &name
				}
			}
			if stage == "package_done" {
				d.DonePackages = min(d.TotalPackages, w.baseDone+anyInt(ev["done_packages"]))
			}
		})
		return
	}
	w.log.addLine([]byte(line))
}

func anyInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return 0
}

func countFiles(dirs []string) (int, int64) {
	files, total := 0, int64(0)
	for _, dir := range dirs {
		filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return nil
			case e.IsDir() && e.Name() == ".staging":
				return filepath.SkipDir
			case e.Type().IsRegular():
				if st, err := e.Info(); err == nil {
					files++
					total += st.Size()
				}
			}
			return nil
		})
	}
	return files, total
}

// parseSummary finds the JSON object a script printed, ignoring what precedes it.
func parseSummary(raw []byte) map[string]any {
	text := bytes.TrimSpace(raw)
	for start := 0; start < len(text); {
		var object map[string]any
		if err := json.Unmarshal(text[start:], &object); err == nil {
			return object
		}
		next := bytes.IndexByte(text[start:], '{')
		if next < 0 {
			break
		}
		start += next + 1
	}
	return nil
}

// tailBuffer keeps the last summaryCap bytes written to it.
type tailBuffer struct{ buf []byte }

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if len(b.buf) > summaryCap {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-summaryCap:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) Bytes() []byte { return b.buf }

// taskLog is the log of a task: every line the scripts print goes to log.txt,
// up to logCap bytes; the last line stays at hand for error messages.
type taskLog struct {
	mu        sync.Mutex
	file      *os.File
	size      int64
	pending   []byte
	truncated bool
	last      string
}

func openLog(path string) (*taskLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &taskLog{file: f}, nil
}

func (l *taskLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending = append(l.pending, p...)
	for {
		idx := bytes.IndexByte(l.pending, '\n')
		if idx < 0 {
			break
		}
		l.line(l.pending[:idx])
		l.pending = l.pending[idx+1:]
	}
	if len(l.pending) > 64<<10 {
		l.line(l.pending)
		l.pending = nil
	}
	return len(p), nil
}

func (l *taskLog) line(b []byte) {
	b = bytes.TrimRight(b, "\r")
	if len(b) > 4000 {
		b = append(append(make([]byte, 0, 4003), b[:4000]...), "…"...)
	}
	l.last = string(b)
	if l.truncated {
		return
	}
	if l.size+int64(len(b))+1 > logCap {
		b, l.truncated = []byte("… log truncated at 1 MiB"), true
	}
	line := append(append(make([]byte, 0, len(b)+1), b...), '\n')
	n, _ := l.file.Write(line)
	l.size += int64(n)
}

func (l *taskLog) addLine(b []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.line(b)
}

func (l *taskLog) lastLine() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last != "" {
		return l.last
	}
	if len(l.pending) == 0 {
		return "无输出"
	}
	return string(bytes.TrimSpace(l.pending))
}

func (l *taskLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pending) > 0 {
		l.line(l.pending)
		l.pending = nil
	}
	l.file.Close()
}

// Status returns a task by id, or the newest one when id is empty.
func (s *Service) Status(id string) any {
	id = strings.TrimSpace(id)
	if id == "" {
		id = s.newestTaskID()
	}
	if !taskIDPattern.MatchString(id) {
		return blocked("任务不存在或还没有解密任务")
	}
	data, active := s.lookup(id)
	if data == nil {
		return blocked("任务不存在或还没有解密任务")
	}
	dir := filepath.Join(s.decryptDir(), id)
	logPath := filepath.Join(dir, "log.txt")
	status := &taskStatus{Task: data, LogTail: readLogTail(logPath), LogPath: logPath}
	end := seconds()
	if data.FinishedAt != nil {
		end = *data.FinishedAt
	}
	status.ElapsedS = math.Round((end-data.CreatedAt)*10) / 10
	if !terminal(data.State) {
		switch {
		case !active && staleHeartbeat(filepath.Join(dir, "heartbeat")):
			status.Interrupted = true
			status.StateNote = "任务进程已不存在（服务重启或崩溃遗留），请重新发起"
		case data.DonePackages > 0 && data.StartedAt != nil:
			eta := math.Round((seconds()-*data.StartedAt)/float64(data.DonePackages)*float64(max(0, data.TotalPackages-data.DonePackages))*10) / 10
			status.ETASecs, status.ETAGrade, status.ETABasis = &eta, "candidate", "按已完成包的平均耗时外推"
		default:
			status.ETABasis = "样本不足（尚无包完成），不估算"
		}
	}
	return status
}

// lookup returns a task's state and whether this service is running it.
func (s *Service) lookup(id string) (*Task, bool) {
	s.mu.Lock()
	t := s.tasks[id]
	s.mu.Unlock()
	if t != nil {
		data := t.snapshot()
		return &data, true
	}
	raw, err := os.ReadFile(filepath.Join(s.decryptDir(), id, "status.json"))
	if err != nil {
		return nil, false
	}
	var data Task
	if json.Unmarshal(raw, &data) != nil || data.TaskID != id {
		return nil, false
	}
	return &data, false
}

func staleHeartbeat(path string) bool {
	st, err := os.Stat(path)
	return err != nil || time.Since(st.ModTime()) > heartbeatStale
}

func readLogTail(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return []string{}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return []string{}
	}
	buf := make([]byte, min(st.Size(), 16<<10))
	if _, err := f.ReadAt(buf, st.Size()-int64(len(buf))); err != nil && !errors.Is(err, io.EOF) {
		return []string{}
	}
	lines := []string{}
	for _, line := range strings.Split(strings.TrimRight(string(buf), "\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines[max(0, len(lines)-logTailLines):]
}

// taskIDs lists the recorded tasks, newest record first.
func (s *Service) taskIDs() []string {
	entries, _ := os.ReadDir(s.decryptDir())
	type row struct {
		id   string
		when time.Time
	}
	rows := []row{}
	for _, e := range entries {
		if !e.IsDir() || !taskIDPattern.MatchString(e.Name()) {
			continue
		}
		if st, err := os.Stat(filepath.Join(s.decryptDir(), e.Name(), "status.json")); err == nil {
			rows = append(rows, row{e.Name(), st.ModTime()})
		}
	}
	slices.SortFunc(rows, func(a, b row) int { return b.when.Compare(a.when) })
	ids := []string{}
	for _, r := range rows {
		ids = append(ids, r.id)
	}
	return ids
}

func (s *Service) newestTaskID() string {
	ids := s.taskIDs()
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// pruneLocked deletes the records of terminal tasks beyond the newest
// maxRetainedTasks; the caller holds s.mu.
func (s *Service) pruneLocked() {
	ids := s.taskIDs()
	for _, id := range ids[min(len(ids), maxRetainedTasks):] {
		if _, active := s.tasks[id]; active {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.decryptDir(), id, "status.json"))
		if err != nil {
			continue
		}
		var data Task
		if json.Unmarshal(raw, &data) != nil || !terminal(data.State) {
			continue
		}
		os.RemoveAll(filepath.Join(s.decryptDir(), id))
	}
}

// List returns the newest tasks without their logs and package lists.
func (s *Service) List(limit int) map[string]any {
	rows := []any{}
	ids := s.taskIDs()
	for _, id := range ids[:min(len(ids), clamp(limit, 1, 50))] {
		status, ok := s.Status(id).(*taskStatus)
		if !ok {
			continue
		}
		raw, _ := json.Marshal(status)
		var row map[string]any
		json.Unmarshal(raw, &row)
		for _, key := range []string{"log_tail", "packages", "notes", "summary"} {
			delete(row, key)
		}
		rows = append(rows, row)
	}
	return map[string]any{"grade": "confirmed", "ok": true, "count": len(rows), "tasks": rows}
}

// Cancel asks a task to stop.
func (s *Service) Cancel(id string) map[string]any {
	status, ok := s.Status(strings.TrimSpace(id)).(*taskStatus)
	if !ok {
		return blocked("任务不存在或还没有解密任务")
	}
	if terminal(status.State) {
		return map[string]any{"grade": "confirmed", "ok": true, "task_id": status.TaskID, "state": status.State, "cancel_requested": false, "note": "任务已经结束，无需取消"}
	}
	if err := os.WriteFile(filepath.Join(s.decryptDir(), status.TaskID, "cancel"), nil, 0o600); err != nil {
		return blocked("无法写入取消标记")
	}
	return map[string]any{"grade": "confirmed", "ok": true, "task_id": status.TaskID, "state": "cancel_requested", "cancel_requested": true}
}

// StartDecrypt starts decrypting the cached packages of appid with the
// defaults scan.run's auto-decrypt needs; it is what scan.Source expects.
func (s *Service) StartDecrypt(appid string) map[string]any {
	return s.Start(Options{AppID: appid, Source: "runtime_profile", Restore: true, Timeout: 180})
}
