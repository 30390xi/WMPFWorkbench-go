package catalog

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func (e *projectExports) bindProject(root *os.Root, t *exportTask) error {
	if e.open == nil || len(e.local.Roots) != 1 {
		return errors.New("runtime_profile requires a normal host with a single profile")
	}
	id, err := projectAppID(root)
	if err != nil || !ValidAppID(id) {
		return errors.New("runtime_profile requires a valid appid in the selected project's project.config.json")
	}
	if t.AppID != "" && t.AppID != id {
		return errors.New("appid does not match the selected project")
	}
	if v := t.Version; v != "" && (strings.HasPrefix(v, ".") || strings.ContainsAny(v, `/\:`) || !fs.ValidPath(v)) {
		return errors.New("invalid package version")
	}
	t.AppID = id
	return nil
}

func (e *projectExports) runtimePackages(ctx context.Context, project *os.Root, t *exportTask) (*os.Root, []os.FileInfo, func() bool, error) {
	e.mu.Lock()
	if ctx.Err() == nil {
		t.Phase, t.Progress.Stage = "启动或复用工程", "launch"
	}
	e.mu.Unlock()
	active, err := e.open(ctx, t.AppID)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, nil, nil, err
	}
	e.mu.Lock()
	if ctx.Err() == nil {
		t.Phase, t.Progress.Stage = "等待运行时原包写入", "waiting_for_package"
	}
	e.mu.Unlock()
	valid := func() bool {
		matched, err := ProjectMatches(project, t.AppID)
		return err == nil && matched && active()
	}
	// Startup may precede the package write. Never combine versions or infer
	// which one is active from directory names or modification timestamps.
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	var previous []os.FileInfo
	var version string
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		if !valid() {
			return nil, nil, nil, errors.New("project or active session changed")
		}
		root, files, v, err := e.local.projectSnapshot(ctx, t.AppID, t.Version, t.all)
		if err != nil {
			return nil, nil, nil, err
		}
		if root != nil {
			if version == v && slices.EqualFunc(previous, files, sameBuild) {
				e.mu.Lock()
				t.Version = v
				t.setFiles(files)
				e.mu.Unlock()
				return root, files, valid, nil
			}
			root.Close()
		}
		previous, version = files, v
		select {
		case <-ctx.Done():
			return nil, nil, nil, ctx.Err()
		case <-deadline.C:
			return nil, nil, nil, errors.New("no stable main package for this project and version after 30 seconds")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func sameBuild(a, b os.FileInfo) bool {
	return a.Name() == b.Name() && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// Only use a single unambiguous account within the operator's profile. Read
// directory entries and file metadata only. No package parsing or decoding.
func (l *Local) projectSnapshot(ctx context.Context, id, version string, all bool) (*os.Root, []os.FileInfo, string, error) {
	dirs, err := l.discoverApplets()
	if err != nil || len(dirs) > 1 {
		return nil, nil, "", errors.New("a dedicated single-account runtime profile is required")
	}
	if len(dirs) == 0 {
		return nil, nil, "", nil
	}
	profile, err := os.OpenRoot(l.Roots[0].Path)
	if err != nil {
		return nil, nil, "", errors.New("runtime profile unavailable")
	}
	defer profile.Close()
	base := ""
	for _, part := range []string{"users", dirs[0].UID, "applet", "packages", id} {
		base = filepath.Join(base, part)
		info, err := profile.Lstat(base)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, "", nil
		}
		if err != nil || !info.IsDir() {
			return nil, nil, "", errors.New("invalid project package directory")
		}
	}
	entries, err := fs.ReadDir(profile.FS(), filepath.ToSlash(base))
	if err != nil {
		return nil, nil, "", errors.New("cannot list package versions")
	}
	selected := ""
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || version != "" && entry.Name() != version {
			continue
		}
		info, err := profile.Lstat(filepath.Join(base, entry.Name(), "__APP__.wxapkg"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return nil, nil, "", errors.New("invalid main package file")
		}
		if selected != "" {
			return nil, nil, "", errors.New("multiple local versions; specify version from package.resolve")
		}
		selected = entry.Name()
	}
	if selected == "" {
		return nil, nil, "", nil
	}
	root, err := profile.OpenRoot(filepath.Join(base, selected))
	if err != nil {
		return nil, nil, "", errors.New("package version unavailable")
	}
	files, err := projectPackages(ctx, root, all)
	if err != nil {
		root.Close()
		if ctx.Err() != nil {
			return nil, nil, "", ctx.Err()
		}
		return nil, nil, "", errors.New("cannot read runtime package files")
	}
	main := false
	for _, f := range files {
		if f.Size() == 0 {
			root.Close()
			return nil, nil, "", nil
		}
		main = main || classifyPackageKind(f.Name()) == "main"
	}
	if !main {
		root.Close()
		return nil, nil, "", nil
	}
	slices.SortFunc(files, func(a, b os.FileInfo) int { return strings.Compare(a.Name(), b.Name()) })
	return root, files, selected, nil
}
