// Package export runs wxapkg-dump package downloads as background tasks so
// callers return immediately and poll for progress instead of blocking.
package export

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"wmpf-lab/session/dumpclient"
)

// Options mirrors /api/ilink/download request fields.
type Options = dumpclient.DownloadOptions

const (
	// TaskHistoryLimit bounds the in-memory status table.
	TaskHistoryLimit = 20
	// DownloadSlots bounds concurrent sidecar downloads.
	DownloadSlots = 3
)

type task struct {
	id        string
	created   time.Time
	mu        sync.Mutex
	state     string // queued | running | done | failed | cancelled
	phase     string
	startedAt time.Time
	finished  time.Time
	result    dumpclient.DownloadResult
	reason    string
	cancel    context.CancelFunc
	progress  dumpclient.Progress
}

func (t *task) snapshot() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	elapsed := int64(0)
	if !t.startedAt.IsZero() {
		end := t.finished
		if end.IsZero() {
			end = time.Now()
		}
		elapsed = end.Sub(t.startedAt).Milliseconds()
	}
	out := map[string]any{
		"task_id":    t.id,
		"state":      t.state,
		"phase":      t.phase,
		"elapsed_ms": elapsed,
		"created_at": t.created.Unix(),
	}
	if t.progress.Total > 0 {
		out["progress"] = map[string]any{
			"done":    t.progress.Done,
			"total":   t.progress.Total,
			"module":  t.progress.Module,
			"stage":   t.progress.Stage,
			"message": t.progress.Message,
		}
	} else if t.progress.Message != "" {
		out["progress"] = map[string]any{"stage": t.progress.Stage, "message": t.progress.Message}
	}
	if !t.finished.IsZero() {
		out["finished_at"] = t.finished.Unix()
	}
	switch t.state {
	case "done":
		out["ok"] = true
		packages := make([]any, 0, len(t.result.Packages))
		for _, p := range t.result.Packages {
			packages = append(packages, map[string]any{
				"module": p.Module, "type": p.Type, "size": p.Size, "path": p.Path, "error": p.Error,
			})
		}
		out["result"] = map[string]any{
			"appid":        t.result.AppID,
			"username":     t.result.Username,
			"out_dir":      t.result.OutDir,
			"unpacked_dir": t.result.UnpackedDir,
			"packages":     packages,
		}
	case "failed":
		out["ok"] = false
		out["reason"] = t.reason
	}
	return out
}

// Manager owns the background download tasks of one sidecar client.
type Manager struct {
	client *dumpclient.Client
	mu     sync.Mutex
	tasks  map[string]*task
	order  []string
	sem    chan struct{}
	wg     sync.WaitGroup
	closed bool
}

// New returns a manager bound to c.
func New(c *dumpclient.Client) *Manager {
	return &Manager{
		client: c,
		tasks:  map[string]*task{},
		sem:    make(chan struct{}, DownloadSlots),
	}
}

// Start enqueues a download and returns a task id immediately.
func (m *Manager) Start(ctx context.Context, o Options) (map[string]any, error) {
	if m == nil || m.client == nil {
		return nil, errors.New("导出任务服务未初始化")
	}
	if o.AppID == "" && o.Username == "" {
		return nil, errors.New("appid 或 username 必填")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(b[:])
	runCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t := &task{id: id, state: "queued", phase: "等待处理", created: time.Now(), cancel: cancel}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		return nil, errors.New("导出任务服务已关闭")
	}
	m.tasks[id] = t
	m.order = append(m.order, id)
	if len(m.order) > TaskHistoryLimit {
		old := m.order[0]
		m.order = m.order[1:]
		if oldt := m.tasks[old]; oldt != nil {
			oldt.mu.Lock()
			if oldt.state == "queued" || oldt.state == "running" {
				oldt.state = "cancelled"
				oldt.phase = "已取消"
				oldt.finished = time.Now()
			}
			oldCancel := oldt.cancel
			oldt.mu.Unlock()
			if oldCancel != nil {
				oldCancel()
			}
		}
		delete(m.tasks, old)
	}
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer cancel()
		select {
		case m.sem <- struct{}{}:
			defer func() { <-m.sem }()
		case <-runCtx.Done():
			t.mu.Lock()
			if t.state != "cancelled" {
				t.state, t.phase, t.finished = "cancelled", "已取消", time.Now()
			}
			t.mu.Unlock()
			return
		}
		t.mu.Lock()
		if t.state == "cancelled" {
			t.mu.Unlock()
			return
		}
		t.state, t.phase, t.startedAt = "running", "连接导出服务", time.Now()
		t.mu.Unlock()

		if err := m.client.Ensure(runCtx); err != nil {
			now := time.Now()
			t.mu.Lock()
			if runCtx.Err() != nil || t.state == "cancelled" {
				t.state, t.phase, t.reason = "cancelled", "已取消", "任务已取消"
			} else {
				t.state, t.phase, t.reason = "failed", "失败", err.Error()
			}
			t.finished = now
			t.mu.Unlock()
			return
		}
		evCtx, stopEvents := context.WithCancel(runCtx)
		evDone := make(chan struct{})
		go func() {
			defer close(evDone)
			_ = m.client.SubscribeEvents(evCtx, func(p dumpclient.Progress) {
				t.mu.Lock()
				defer t.mu.Unlock()
				if t.state != "running" && t.state != "queued" {
					return
				}
				t.progress = p
				switch p.Stage {
				case "download":
					t.phase = "下载分包 " + strconv.Itoa(p.Done) + "/" + strconv.Itoa(p.Total)
				case "reconstruct":
					t.phase = "解包重建 " + strconv.Itoa(p.Done) + "/" + strconv.Itoa(p.Total)
				case "done":
					t.phase = "下载完成，等待解包"
				}
			})
		}()
		t.mu.Lock()
		if t.state == "running" {
			t.phase = "连接导出服务，等待分包列表"
		}
		t.mu.Unlock()
		res, err := m.client.Download(runCtx, o)
		stopEvents()
		select {
		case <-evDone:
		case <-time.After(500 * time.Millisecond):
		}
		now := time.Now()
		t.mu.Lock()
		t.finished = now
		switch {
		case t.state == "cancelled":
			t.phase = "已取消"
			if t.reason == "" {
				t.reason = "任务已取消"
			}
		case err != nil && (runCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
			t.state, t.phase, t.reason = "cancelled", "已取消", "任务已取消"
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				t.state, t.phase, t.reason = "failed", "失败", "导出超时（10 分钟）"
			}
		case err != nil:
			t.state, t.phase, t.reason = "failed", "失败", err.Error()
		default:
			t.state, t.phase, t.result = "done", "完成", res
		}
		t.mu.Unlock()
	}()
	return map[string]any{
		"ok": true, "task_id": id, "state": "queued",
		"hint": "用 export_status 查询进度",
	}, nil
}

// Status returns one task's snapshot, or the most recent task when id is empty.
func (m *Manager) Status(id string) map[string]any {
	if m == nil {
		return map[string]any{"ok": false, "state": "unknown", "task_id": id, "reason": "任务不存在"}
	}
	m.mu.Lock()
	if id == "" && len(m.order) > 0 {
		id = m.order[len(m.order)-1]
	}
	t := m.tasks[id]
	m.mu.Unlock()
	if t == nil {
		return map[string]any{"ok": false, "state": "unknown", "task_id": id, "reason": "任务不存在"}
	}
	return t.snapshot()
}

// Cancel asks a task to stop.
func (m *Manager) Cancel(id string) map[string]any {
	if m == nil {
		return map[string]any{"ok": false, "reason": "任务不存在"}
	}
	m.mu.Lock()
	t := m.tasks[id]
	m.mu.Unlock()
	if t == nil {
		return map[string]any{"ok": false, "reason": "任务不存在"}
	}
	t.mu.Lock()
	if t.cancel != nil {
		t.cancel()
	}
	if t.state == "queued" || t.state == "running" {
		t.state = "cancelled"
		t.phase = "已取消"
		t.finished = time.Now()
	}
	t.mu.Unlock()
	return t.snapshot()
}

// List returns task snapshots newest-first, bounded by limit (0 returns all).
func (m *Manager) List(limit int) []any {
	if m == nil {
		return []any{}
	}
	m.mu.Lock()
	out := make([]any, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		if t := m.tasks[m.order[i]]; t != nil {
			out = append(out, t.snapshot())
		}
	}
	m.mu.Unlock()
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Close cancels every task and waits for the goroutines to finish.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	cancels := make([]context.CancelFunc, 0, len(m.tasks))
	for _, t := range m.tasks {
		t.mu.Lock()
		if t.cancel != nil {
			cancels = append(cancels, t.cancel)
		}
		if t.state == "queued" || t.state == "running" {
			t.state, t.phase, t.finished = "cancelled", "已取消", time.Now()
		}
		t.mu.Unlock()
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	m.wg.Wait()
}

// String reports a short description for diagnostics.
func (m *Manager) String() string {
	if m == nil {
		return "export.Manager(nil)"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return fmt.Sprintf("export.Manager(tasks=%d)", len(m.tasks))
}
