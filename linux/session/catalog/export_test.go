package catalog

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProjectBuildExport(t *testing.T) {
	e := &projectExports{project: t.TempDir(), dir: filepath.Join(t.TempDir(), "exports")}
	defer e.shutdown()
	ctx := t.Context()
	empty, err := e.status(ctx, nil)
	if err != nil || empty.(map[string]any)["state"] != "unknown" {
		t.Fatalf("empty history: %v %v", empty, err)
	}
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(e.project, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("unrelated.txt")
	if err := os.Symlink(filepath.Join(e.project, "unrelated.txt"), filepath.Join(e.project, "link.wxapkg")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.start(ctx, nil); err == nil {
		t.Fatal("selected a symlink as the sole package")
	}
	write("_a.wxapkg")
	write("_b.wxapkg")
	if _, err := e.start(ctx, nil); err == nil {
		t.Fatal("ambiguous main package")
	}
	write("__APP__.wxapkg")
	for _, args := range []string{`{"unpack":true}`, `{"out_dir":"/tmp"}`, `{"appid":"other"}`} {
		if _, err := e.start(ctx, json.RawMessage(args)); err == nil {
			t.Fatal("accepted", args)
		}
	}
	for _, tc := range []struct {
		args  string
		count int
	}{{`{}`, 1}, {`{"all_packages":true}`, 3}} {
		started, err := e.start(ctx, json.RawMessage(tc.args))
		if err != nil {
			t.Fatal(err)
		}
		<-e.done
		id := started.(exportTask).ID
		value, err := e.status(ctx, json.RawMessage(`{"task_id":"`+id+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		job := value.(exportTask)
		latest, err := e.status(ctx, nil)
		if err != nil || latest.(exportTask).ID != id || job.Result == nil || job.Progress.Done != tc.count || job.Progress.Total != tc.count {
			t.Fatalf("latest export: %+v %v", latest, err)
		}
		entries, err := os.ReadDir(job.Result.OutDir)
		if err != nil || len(entries) != tc.count || job.State != "done" || filepath.Dir(job.Result.OutDir) != e.dir {
			t.Fatalf("wrong export: %+v %v", job, err)
		}
		var size int64
		for _, entry := range entries {
			name := entry.Name()
			if tc.count == 1 && name != "__APP__.wxapkg" {
				t.Fatal("wrong main package", name)
			}
			data, err := os.ReadFile(filepath.Join(job.Result.OutDir, name))
			if err != nil || string(data) != name {
				t.Fatalf("wrong package %s: %v", name, err)
			}
			size += int64(len(data))
		}
		if job.Total != size || job.Bytes != size {
			t.Fatalf("wrong byte counts: %+v", job)
		}
		var published int64
		for _, pkg := range job.Result.Packages {
			if pkg.Path != filepath.Join(job.Result.OutDir, pkg.Module) || pkg.Size != int64(len(pkg.Module)) {
				t.Fatalf("wrong published package: %+v", pkg)
			}
			published += pkg.Size
		}
		if published != size || len(job.Result.Packages) != tc.count {
			t.Fatalf("incomplete export result: %+v", job.Result)
		}
	}
	list, err := e.status(ctx, json.RawMessage(`{"action":"list","limit":1}`))
	if err != nil {
		t.Fatal(err)
	}
	items := list.(map[string]any)["items"].([]exportTask)
	if len(items) != 1 || items[0].Progress.Total != 3 {
		t.Fatalf("wrong latest export: %+v", items)
	}
}

func TestCancelledExportDiscardsStage(t *testing.T) {
	// Cancel before the first copy to exercise publication without a timing race.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := &projectExports{dir: t.TempDir(), cancel: cancel, done: make(chan struct{}), tasks: []exportTask{{ID: "test", State: "running"}}}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("main.wxapkg", []byte("build"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := projectPackages(ctx, root, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.status(t.Context(), json.RawMessage(`{"action":"cancel"}`)); err == nil || ctx.Err() != nil {
		t.Fatal("cancel without id targeted the latest job")
	}
	if _, err := e.status(t.Context(), json.RawMessage(`{"action":"cancel","task_id":"test"}`)); err != nil {
		t.Fatal(err)
	}
	e.run(ctx, root, files, &e.tasks[0])
	entries, err := os.ReadDir(e.dir)
	if err != nil || len(entries) != 0 || e.tasks[0].State != "cancelled" || e.tasks[0].Result != nil {
		t.Fatalf("cancelled export: %v %v %v", e.tasks, entries, err)
	}
}

func TestExportElapsedStopsAtFailure(t *testing.T) {
	start := time.Unix(100, 0)
	job := exportTask{started: start, State: "running"}
	if elapsed := job.snapshot(start.Add(1250 * time.Millisecond)).Elapsed; elapsed != 1250 {
		t.Fatalf("elapsed = %d", elapsed)
	}
	e := &projectExports{project: t.TempDir(), dir: filepath.Join(t.TempDir(), "not-a-directory")}
	defer e.shutdown()
	writeFixtureFile(t, filepath.Join(e.project, "test.wxapkg"), []byte("test"))
	writeFixtureFile(t, e.dir, []byte("keep"))
	if _, err := e.start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	<-e.done
	job = e.tasks[0]
	if job.State != "failed" || job.OK || job.Reason == "" || job.Result != nil || job.Finished == 0 || job.snapshot(time.Now().Add(time.Hour)).Elapsed != job.Elapsed {
		t.Fatalf("wrong failure snapshot: %+v", job)
	}
}

func TestPartialExportIsNotPublished(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := &projectExports{dir: t.TempDir(), cancel: cancel, done: make(chan struct{})}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one.wxapkg", "two.wxapkg"} {
		if err := root.WriteFile(name, []byte("build"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := projectPackages(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Remove(files[1].Name()); err != nil {
		t.Fatal(err)
	}
	job := exportTask{ID: "changed", Progress: exportProgress{Total: 2}}
	e.run(ctx, root, files, &job)
	entries, err := os.ReadDir(e.dir)
	if err != nil || len(entries) != 0 || job.Progress.Done != 1 || job.State != "failed" || job.Result != nil {
		t.Fatalf("partial export: %+v %v %v", job, entries, err)
	}
}
