package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"wmpf-lab/session/toolkit"
)

// ProjectRoutes always reads the selected local project's app.json.
func ProjectRoutes(project string, checkSession toolkit.ProjectCheck) toolkit.Tool {
	return toolkit.Tool{
		Name:        "route.list",
		Description: "列出 -project 下 app.json 声明的主包页、分包页和标签页。可传 session_id 核对活动小程序和工程 AppID。仅显示本地配置。",
		Schema:      `{"type":"object","properties":{"session_id":{"type":"string","minLength":1}},"additionalProperties":false}`,
		Call: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args struct {
				Session json.RawMessage `json:"session_id"`
			}
			if err := decodeArguments(raw, &args); err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			root, err := os.OpenRoot(project)
			if err != nil {
				return nil, err
			}
			defer root.Close()
			if err := checkSession.Verify(ctx, root, args.Session); err != nil {
				return nil, err
			}
			return readPages(root)
		},
	}
}

// ProjectPageMap returns nil without reading pages when the selected local
// project belongs to another applet.
func ProjectPageMap(project, appID string) (map[string]any, error) {
	root, err := os.OpenRoot(project)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	matched, err := ProjectMatches(root, appID)
	if err != nil || !matched {
		return nil, err
	}
	return readPages(root)
}

// ProjectMatches checks the manifest on the same open directory used for the read.
func ProjectMatches(root *os.Root, appID string) (bool, error) {
	id, err := projectAppID(root)
	return err == nil && ValidAppID(id) && id == appID, err
}

func projectAppID(root *os.Root) (string, error) {
	data, err := readManifest(root, "project.config.json")
	if err != nil {
		return "", err
	}
	var config struct {
		AppID string `json:"appid"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return "", err
	}
	return config.AppID, nil
}

func readPages(root *os.Root) (map[string]any, error) {
	data, err := readManifest(root, "app.json")
	if err != nil {
		return nil, err
	}
	return declaredPages(data)
}

func readManifest(root *os.Root, name string) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const maxManifest = 2 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxManifest+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifest {
		return nil, fmt.Errorf("%s exceeds 2 MiB", name)
	}
	return bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), nil
}

type projectPage struct {
	Path        string `json:"path"`
	Subpackage  string `json:"subpackage,omitempty"`
	Independent bool   `json:"independent,omitempty"`
	Tab         bool   `json:"tab"`
}

func declaredPages(data []byte) (map[string]any, error) {
	var manifest struct {
		Pages       []string `json:"pages"`
		Entry       string   `json:"entryPagePath"`
		Subpackages []struct {
			Root        string   `json:"root"`
			Pages       []string `json:"pages"`
			Independent bool     `json:"independent"`
		} `json:"subPackages"`
		TabBar struct {
			List []struct{ PagePath string } `json:"list"`
		} `json:"tabBar"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("app.json: %w", err)
	}
	if len(manifest.Pages) == 0 {
		return nil, errors.New("app.json has no main pages")
	}
	pages := make([]projectPage, 0, len(manifest.Pages))
	positions := make(map[string]int)
	valid := func(value string) bool {
		return value != "." && fs.ValidPath(value) && !strings.ContainsAny(value, "?#\\:")
	}
	appendPages := func(root string, paths []string, independent bool) error {
		for _, page := range paths {
			if !valid(page) {
				return errors.New("invalid page path in app.json")
			}
			if root != "" {
				page = root + "/" + page
			}
			if _, exists := positions[page]; exists {
				return errors.New("duplicate page in app.json")
			}
			positions[page] = len(pages)
			pages = append(pages, projectPage{Path: page, Subpackage: root, Independent: independent})
		}
		return nil
	}
	if err := appendPages("", manifest.Pages, false); err != nil {
		return nil, err
	}
	for _, sub := range manifest.Subpackages {
		root := strings.TrimSuffix(sub.Root, "/")
		if !valid(root) {
			return nil, errors.New("invalid subpackage root in app.json")
		}
		if err := appendPages(root, sub.Pages, sub.Independent); err != nil {
			return nil, err
		}
	}
	for _, tab := range manifest.TabBar.List {
		idx, exists := positions[tab.PagePath]
		if !exists || pages[idx].Subpackage != "" {
			return nil, errors.New("tabBar page missing from main pages")
		}
		pages[idx].Tab = true
	}
	if manifest.Entry == "" {
		manifest.Entry = manifest.Pages[0]
	}
	if _, exists := positions[manifest.Entry]; !exists {
		return nil, errors.New("entryPagePath is not a declared page")
	}
	return map[string]any{"source": "app.json", "entry": manifest.Entry, "count": len(pages), "pages": pages}, nil
}
