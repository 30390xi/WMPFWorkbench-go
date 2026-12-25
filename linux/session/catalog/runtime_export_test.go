package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestRuntimeProjectExport(t *testing.T) {
	const id = "wx0123456789abcdef"
	profile, work, project := t.TempDir(), t.TempDir(), t.TempDir()
	writeFixtureFile(t, filepath.Join(project, "project.config.json"), []byte(`{"appid":"`+id+`"}`))
	writeFixtureFile(t, filepath.Join(project, "__APP__.wxapkg"), []byte("unrelated local build"))
	launched := make(chan string, 1)
	var active atomic.Bool
	e := &projectExports{project: project, dir: filepath.Join(work, "exports"), local: NewLocal([]Root{{Path: profile}}, work),
		open: func(ctx context.Context, appID string) (func() bool, error) {
			active.Store(true)
			select {
			case launched <- appID:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return active.Load, nil
		}}
	defer e.shutdown()
	for _, args := range []string{`{"appid":"wxfedcba9876543210"}`, `{"source":"runtime_profile","version":"../7"}`, `{"source":"appstore"}`, `{"source":"runtime_profile","unpack":true}`} {
		if _, err := e.start(t.Context(), json.RawMessage(args)); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
	start := func(args string) string {
		t.Helper()
		r, err := e.start(t.Context(), json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-launched:
			if got != id {
				t.Fatalf("opened %q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("host was not started")
		}
		return r.(exportTask).ID
	}
	finish := func(state string) exportTask {
		t.Helper()
		select {
		case <-e.done:
		case <-time.After(4 * time.Second):
			t.Fatal("export did not finish")
		}
		job := e.tasks[len(e.tasks)-1]
		if job.State != state || (job.Result != nil) != (state == "done") {
			t.Fatalf("expected %s, got %+v", state, job)
		}
		return job
	}
	const args = `{"source":"runtime_profile"}`
	cancelID := start(args)
	if _, err := e.status(t.Context(), json.RawMessage(`{"action":"cancel","task_id":"`+cancelID+`"}`)); err != nil {
		t.Fatal(err)
	}
	finish("cancelled")
	start(args)
	active.Store(false)
	finish("failed")
	base := filepath.Join(profile, "users", "account", "applet", "packages", id)
	main := bytes.Repeat([]byte{0, 0xff, 2, 8}, 40000)
	start(`{"appid":"` + id + `","all_packages":true}`)
	writeFixtureFile(t, filepath.Join(base, "7", "_part.wxapkg"), []byte("part"))
	writeFixtureFile(t, filepath.Join(base, "7", "__APP__.wxapkg"), main)
	job := finish("done")
	if job.Result.AppID != id || job.Result.Version != "7" || job.Result.UnpackedDir != "" || job.Progress.Done != 2 || job.Bytes != int64(len(main)+4) || job.Total != job.Bytes {
		t.Fatalf("wrong output: %+v", job)
	}
	got, err := os.ReadFile(filepath.Join(job.Result.OutDir, "__APP__.wxapkg"))
	if err != nil || !bytes.Equal(got, main) {
		t.Fatalf("package changed: %v", err)
	}
	writeFixtureFile(t, filepath.Join(base, "8", "__APP__.wxapkg"), []byte("version eight"))
	start(args)
	finish("failed")
	start(`{"source":"runtime_profile","version":"8"}`)
	job = finish("done")
	if job.Progress.Done != 1 || job.Bytes != 13 || job.Version != "8" {
		t.Fatalf("wrong version: %+v", job)
	}
	if err := os.Symlink(filepath.Join(base, "8", "__APP__.wxapkg"), filepath.Join(base, "7", "link.wxapkg")); err != nil {
		t.Fatal(err)
	}
	start(`{"source":"runtime_profile","version":"7"}`)
	job = finish("done")
	if job.Progress.Done != 1 || job.Bytes != int64(len(main)) {
		t.Fatalf("main selection: %+v", job)
	}
	writeFixtureFile(t, filepath.Join(profile, "users", "second", "applet", "packages", id, "9", "__APP__.wxapkg"), main)
	start(args)
	finish("failed")
	entries, err := os.ReadDir(e.dir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("incomplete exports left files: %v %v", entries, err)
	}
}
