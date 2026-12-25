package dumpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type listenerIdentity struct {
	PID  int
	Path string
}

func (c *Client) supportsKeepAlive(ctx context.Context) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodOptions, c.opts.BaseURL+keepAlivePath, nil)
	if err != nil {
		return false, err
	}
	if c.opts.AdminKey != "" {
		req.Header.Set("x-admin-key", c.opts.AdminKey)
	}
	cli := *c.http
	if cli.Timeout == 0 || cli.Timeout > 3*time.Second {
		cli.Timeout = 3 * time.Second
	}
	resp, err := cli.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	protocol := strings.TrimSpace(resp.Header.Get("x-api-protocol"))
	allowPost := false
	for _, method := range strings.Split(resp.Header.Get("Allow"), ",") {
		if strings.EqualFold(strings.TrimSpace(method), http.MethodPost) {
			allowPost = true
			break
		}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if protocol != "" || (readErr == nil && isSidecarEnvelope(body)) {
			return true, nil
		}
		return false, fmt.Errorf("OPTIONS %s 返回 HTTP %d 但不是 wxapkg-dump 响应", keepAlivePath, resp.StatusCode)
	}
	switch resp.StatusCode {
	case http.StatusMethodNotAllowed:
		return allowPost, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("探测账号保活接口返回 HTTP %d", resp.StatusCode)
	}
}

func isSidecarEnvelope(body []byte) bool {
	var env Envelope
	return json.Unmarshal(body, &env) == nil && env.OK && env.Command != ""
}

func isSidecarImage(path string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	return base == "wxapkg-dump" || base == "wx-dump" || base == "wxapkg-dump.exe"
}

func isManagedSidecarPath(path, managedDir string) bool {
	if strings.TrimSpace(path) == "" || strings.TrimSpace(managedDir) == "" || !isSidecarImage(path) {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	absRoot, err := filepath.Abs(managedDir)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (c *Client) listenerIdentity(ctx context.Context) (listenerIdentity, bool) {
	if h, err := c.Health(ctx); err == nil && strings.TrimSpace(h.Exe) != "" {
		return listenerIdentity{PID: h.PID, Path: h.Exe}, true
	}
	return listenerIdentity{}, false
}

func (c *Client) incompatibleSidecarError() error {
	id, ok := c.listenerIdentity(context.Background())
	if !ok || id.Path == "" {
		return fmt.Errorf("端口 %d 被不兼容的 wxapkg-dump 占用（无法确认进程身份）；请更新 sidecar 或手动结束占用进程", c.port())
	}
	return fmt.Errorf("检测到不兼容的 wxapkg-dump（PID %d，%s）；请更新到当前版本并重启", id.PID, id.Path)
}

func (c *Client) replaceIncompatibleSidecar(ctx context.Context) error {
	id, ok := c.listenerIdentity(ctx)
	if !ok || id.PID <= 0 || !isManagedSidecarPath(id.Path, c.opts.ManagedDir) {
		return c.incompatibleSidecarError()
	}
	c.Stop()
	if err := syscallKill(id.PID); err != nil {
		return fmt.Errorf("终止旧版 sidecar（PID %d）失败：%w", id.PID, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !c.Reachable(ctx) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("旧版 sidecar（PID %d）已终止，但端口 %d 仍未释放", id.PID, c.port())
}

func syscallKill(pid int) error {
	if pid <= 0 {
		return errors.New("invalid pid")
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
