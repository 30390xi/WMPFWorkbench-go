package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// ExtractOptions tunes Extract.
type ExtractOptions struct {
	Limit   int  // rows per section, 1–200
	Offset  int  // first row of request_urls to return
	PageMap bool // add the static page map
}

// Surface is what a restored project tells without running it. Every list is
// candidate evidence: a URL or a cloud function name in the code does not mean
// the endpoint is reachable.
type Surface struct {
	AppID               string            `json:"appid"`
	SourceDir           string            `json:"source_dir"`
	ScannedFiles        int               `json:"scanned_files"`
	ConfigFile          string            `json:"config_file,omitempty"`
	RequestURLsTotal    int               `json:"request_urls_total"`
	WxAPIURLsTotal      int               `json:"wx_api_urls_total"`
	CloudFunctionsTotal int               `json:"cloud_functions_total"`
	HostsTotal          int               `json:"hosts_total"`
	RelativeURLsTotal   int               `json:"relative_urls_total"`
	PagesTotal          int               `json:"pages_total"`
	SubpackagesTotal    int               `json:"subpackages_total"`
	ComponentsTotal     int               `json:"components_total"`
	RelatedAppidsTotal  int               `json:"related_appids_total"`
	RequestURLs         [][2]any          `json:"request_urls"`
	Hosts               [][2]any          `json:"hosts"`
	RelativeURLs        [][2]any          `json:"relative_urls"`
	WxAPIURLs           [][2]any          `json:"wx_api_urls"`
	CloudFunctions      [][2]any          `json:"cloud_functions"`
	CloudEnv            []string          `json:"cloud_env"`
	RelatedAppids       []string          `json:"related_appids"`
	Pages               []Page            `json:"pages"`
	Subpackages         []Subpackage      `json:"subpackages"`
	EntryPagePath       string            `json:"entry_page_path,omitempty"`
	TabBar              []TabItem         `json:"tab_bar"`
	Plugins             map[string]Plugin `json:"plugins,omitempty"`
	Components          [][2]any          `json:"components"`
	ComponentFiles      int               `json:"component_files"`
	WxConfig            map[string]any    `json:"wx_config"`
	WxConfigKeys        []string          `json:"wx_config_keys"`
	WxConfigAssignments map[string]string `json:"wx_config_assignments,omitempty"`
	Limit               int               `json:"limit"`
	Offset              int               `json:"offset"`
	PageMapDir          string            `json:"page_map_dir,omitempty"`
	PageMapTotal        int               `json:"page_map_total,omitempty"`
	PageMap             []PageEntry       `json:"page_map,omitempty"`
	GradeNote           string            `json:"grade_note"`
}

// Page is one route of the app.
type Page struct {
	Route   string `json:"route"`
	Package string `json:"package,omitempty"` // subpackage root; empty for the main package
	Entry   bool   `json:"entry,omitempty"`
	Title   string `json:"title,omitempty"`
}

// Subpackage is one subpackage of the app.
type Subpackage struct {
	Root  string `json:"root"`
	Name  string `json:"name,omitempty"`
	Pages int    `json:"pages"`
}

// TabItem is one entry of the tab bar.
type TabItem struct {
	PagePath string `json:"page_path"`
	Text     string `json:"text"`
}

// Plugin is a plugin the app declares.
type Plugin struct {
	Version    string `json:"version,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Subpackage string `json:"subpackage,omitempty"`
}

// PageEntry is one route of the static page map.
type PageEntry struct {
	Route      string   `json:"route"`
	Package    string   `json:"package,omitempty"`
	Handlers   []string `json:"handlers,omitempty"`
	OpenTypes  []string `json:"open_types,omitempty"`
	Events     []string `json:"events,omitempty"` // event types a compiled template binds
	APIs       []string `json:"apis,omitempty"`
	CloudFuncs []string `json:"cloud_functions,omitempty"`
	Shared     bool     `json:"shared,omitempty"` // APIs come from the main bundles every main page shares
}

type appConfig struct {
	Pages         []string        `json:"pages"`
	SubPackages   []subPackageCfg `json:"subPackages"`
	Subpackages   []subPackageCfg `json:"subpackages"`
	EntryPagePath string          `json:"entryPagePath"`
	TabBar        struct {
		Custom bool      `json:"custom"`
		List   []TabItem `json:"list"`
	} `json:"tabBar"`
	Plugins         map[string]Plugin  `json:"plugins"`
	Page            map[string]pageCfg `json:"page"`
	UsingComponents map[string]string  `json:"usingComponents"`
	Global          struct {
		UsingComponents map[string]string `json:"usingComponents"`
	} `json:"global"`
	raw map[string]json.RawMessage
}

type subPackageCfg struct {
	Root  string   `json:"root"`
	Name  string   `json:"name"`
	Pages []string `json:"pages"`
}

type pageCfg struct {
	Window struct {
		NavigationBarTitleText string `json:"navigationBarTitleText"`
	} `json:"window"`
}

type candidate struct {
	count   int
	sources map[string]bool
	api     string
	note    string
}

type textFile struct {
	rel  string
	path string
	ext  string
}

type componentUse struct {
	path    string
	count   int
	sources map[string]bool
}

type extractor struct {
	opts           ExtractOptions
	dir            string
	files          []textFile
	config         appConfig
	configFile     string
	routes         map[string]bool
	urls           map[string]*candidate
	hosts          map[string]*candidate
	relative       map[string]*candidate
	wxapi          map[string]*candidate
	cloud          map[string]*candidate
	envs           map[string]bool
	appids         map[string]bool
	components     map[string]*componentUse
	componentFiles int
	assignments    map[string]string
	texts          map[string]string
	jsInfo         map[string]pageInfo
	pages          []Page
	subpackages    []Subpackage
}

type pageInfo struct {
	apis, clouds []string
}

const (
	maxFile    = 8 << 20
	maxRead    = 3 << 20
	capSmall   = 80
	capSource  = 8
	capPageMap = 80
)

var (
	reURL              = regexp.MustCompile(`(?:https?|wss?)://[a-zA-Z0-9\-._~:/?#\[\]@!$&'*+,;=%]{4,200}`)
	reCloud            = regexp.MustCompile(`(?s)callFunction\s*\(\s*\{[^{}]{0,200}?name\s*:\s*["']([^"'\\]{1,80})["']`)
	reWeakCloud        = regexp.MustCompile(`(?s)["']name["']\s*:\s*["']([a-zA-Z][\w\-]{2,60})["'][^{}]{0,80}(?:data|success)`)
	reWxRequest        = regexp.MustCompile(`(?s)wx\.(request|uploadFile|downloadFile|connectSocket)\s*\(\s*\{[^{}]{0,300}?url\s*:\s*["']([^'"]{4,200})["']`)
	reCloudInit        = regexp.MustCompile(`(?s)wx\.cloud\.init\s*\(\s*\{[^{}]{0,300}?\benv\s*:\s*["']([^"'\n]{1,80})["']`)
	reEnv              = regexp.MustCompile(`environment\s*:\s*["']([^"'\n]{3,60})["']`)
	reRelated          = regexp.MustCompile(`\bwx[0-9a-f]{16}\b`)
	reURLField         = regexp.MustCompile(`\burl\s*:\s*["']([^"'\s]{2,200})["']`)
	reRootRelative     = regexp.MustCompile(`["'](/[A-Za-z0-9_.~:@!$&*+,;=%-]+(?:/[A-Za-z0-9_.~:@!$&*+,;=%-]+)+/?)["']`)
	reWxConfigAssign   = regexp.MustCompile(`__wxConfig\.([A-Za-z_$][\w$]*)\s*=\s*["']([^"'\n]{1,120})["']`)
	reWxConfigMerge    = regexp.MustCompile(`Object\.assign\(\s*__wxConfig\s*,\s*(\{[^{}]*\})\s*\)`)
	reStringEntry      = regexp.MustCompile(`([A-Za-z_$][\w$]*)\s*:\s*(?:"((?:[^"\\]|\\.)*)"|'((?:[^'\\]|\\.)*)')`)
	reWXMLBind         = regexp.MustCompile(`\b(?:bind|catch):?[A-Za-z]+=["']([A-Za-z0-9_$]+)["']`)
	reWXMLOpenType     = regexp.MustCompile(`\bopen-type=["']([A-Za-z0-9_-]+)["']`)
	reCompiledEvent    = regexp.MustCompile(`['"](bind|catch)([A-Za-z]{1,24})['"]`)
	reCompiledOpenType = regexp.MustCompile(`['"]open-type['"]\s*,\s*['"]([A-Za-z]+)['"]`)
	reJSURLPath        = regexp.MustCompile(`["'](https?://[^"'\\\s]{6,160}|/[a-zA-Z0-9_.-]+/[a-zA-Z0-9_./-]{2,120})["']`)
	reJSCloudName      = regexp.MustCompile(`callFunction\s*\(\s*\{[^}]{0,120}?name\s*:\s*["']([^"']+)["']`)

	scanExts       = map[string]bool{".js": true, ".json": true, ".wxml": true, ".wxs": true, ".html": true, ".htm": true, ".txt": true}
	assetExt       = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true, ".webp": true, ".ico": true, ".bmp": true, ".mp3": true, ".mp4": true, ".wav": true, ".ttf": true, ".woff": true, ".woff2": true, ".lottie": true, ".html": true, ".htm": true, ".js": true, ".css": true, ".map": true, ".pdf": true, ".zip": true}
	staticPrefixes = []string{"/pages/", "/static/", "/assets/", "/images/", "/img/", "/icons/", "/components/", "/wxcomponents/", "/__", "/usr/"}
	assetSuffixes  = []string{".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp"}
	sharedLogic    = []string{"app-service.js", "appservice.app.js"}
)

// Extract reads the restored project in dir and reports its API surface.
func Extract(ctx context.Context, dir string, o ExtractOptions) (*Surface, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("path 不存在：%s", dir)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("path 不是目录：%s", dir)
	}
	if o.Limit < 1 || o.Limit > 200 || o.Offset < 0 {
		return nil, errors.New("limit 应为 1–200，offset 应 ≥ 0")
	}
	x := &extractor{
		opts: o, dir: dir,
		urls: map[string]*candidate{}, hosts: map[string]*candidate{}, relative: map[string]*candidate{},
		wxapi: map[string]*candidate{}, cloud: map[string]*candidate{},
		envs: map[string]bool{}, appids: map[string]bool{},
		components: map[string]*componentUse{}, assignments: map[string]string{},
		texts: map[string]string{}, jsInfo: map[string]pageInfo{},
	}
	if err := x.loadConfig(); err != nil {
		return nil, err
	}
	x.pages, x.subpackages = x.computePages()
	if err := x.walk(ctx); err != nil {
		return nil, err
	}
	if err := x.scan(ctx); err != nil {
		return nil, err
	}
	return x.surface(), nil
}

func (x *extractor) loadConfig() error {
	for _, name := range []string{"app-config.json", "app.json"} {
		raw, err := os.ReadFile(filepath.Join(x.dir, name))
		if err != nil {
			continue
		}
		if json.Unmarshal(raw, &x.config.raw) != nil || x.config.raw == nil {
			return fmt.Errorf("%s 不是 JSON 对象", filepath.Join(x.dir, name))
		}
		if err := json.Unmarshal(raw, &x.config); err != nil {
			return fmt.Errorf("%s：%w", name, err)
		}
		x.configFile = name
		return nil
	}
	return fmt.Errorf("%s 里没有 app-config.json 或 app.json，不是还原后的工程目录", x.dir)
}

func (x *extractor) walk(ctx context.Context) error {
	return filepath.WalkDir(x.dir, func(path string, e fs.DirEntry, err error) error {
		switch {
		case err != nil:
			if path == x.dir {
				return err
			}
			return nil
		case e.IsDir():
			if e.Name() == ".staging" || e.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		case !e.Type().IsRegular():
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := e.Info()
		if err != nil || st.Size() == 0 || st.Size() > maxFile {
			return nil
		}
		if !textish(headOf(path, 2048)) {
			return nil
		}
		rel, err := filepath.Rel(x.dir, path)
		if err != nil {
			return nil
		}
		x.files = append(x.files, textFile{rel: filepath.ToSlash(rel), path: path, ext: strings.ToLower(filepath.Ext(path))})
		return nil
	})
}

// textish reports whether a file is text: UTF-8, without NUL bytes, and not
// one of the binary formats that start with printable bytes.
func textish(head []byte) bool {
	if len(head) == 0 {
		return false
	}
	for _, magic := range []string{"\x89PNG", "\xff\xd8", "RIFF", "GIF8", "wOFF", "wOF2", "\x00\x00\x01\x00", "\x01\x00\x00\x00"} {
		if bytes.HasPrefix(head, []byte(magic)) {
			return false
		}
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return false
	}
	for i := 0; i < 4 && !utf8.Valid(head); i++ {
		head = head[:len(head)-1] // the cut may have split a multi-byte rune
	}
	return utf8.Valid(head)
}

func (x *extractor) scan(ctx context.Context) error {
	for _, f := range x.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !scanExts[f.ext] {
			continue
		}
		text := x.read(f.path)
		if f.ext == ".json" && f.rel != x.configFile {
			x.componentsIn(text, f.rel)
		}
		if f.ext != ".js" {
			continue
		}
		for _, m := range reURL.FindAllString(text, -1) {
			key := strings.SplitN(trimURL(m), "?", 2)[0]
			x.add(x.urls, key, f.rel, "", "")
			if u, err := url.Parse(key); err == nil && u.Host != "" {
				x.add(x.hosts, u.Host, f.rel, "", "")
			}
		}
		paths := map[string]bool{}
		for _, m := range reURLField.FindAllStringSubmatch(text, -1) {
			paths[m[1]] = true
		}
		for _, m := range reRootRelative.FindAllStringSubmatch(text, -1) {
			paths[m[1]] = true
		}
		for p := range paths {
			if x.isEndpoint(p) {
				x.add(x.relative, p, f.rel, "", "")
			}
		}
		for _, m := range reWxRequest.FindAllStringSubmatch(text, -1) {
			x.add(x.wxapi, m[2], f.rel, m[1], "")
		}
		for _, m := range reCloud.FindAllStringSubmatch(text, -1) {
			x.add(x.cloud, m[1], f.rel, "", "")
		}
		for _, m := range reWeakCloud.FindAllStringSubmatch(text, -1) {
			x.add(x.cloud, m[1], f.rel, "", "weaker pattern")
		}
		for _, m := range reCloudInit.FindAllStringSubmatch(text, -1) {
			x.envs[m[1]] = true
		}
		for _, m := range reEnv.FindAllStringSubmatch(text, -1) {
			x.envs[m[1]] = true
		}
		for _, m := range reRelated.FindAllString(text, -1) {
			x.appids[m] = true
		}
		for _, m := range reWxConfigAssign.FindAllStringSubmatch(text, -1) {
			if _, seen := x.assignments[m[1]]; !seen {
				x.assignments[m[1]] = m[2]
			}
		}
		for _, m := range reWxConfigMerge.FindAllStringSubmatch(text, -1) {
			for _, entry := range reStringEntry.FindAllStringSubmatch(m[1], -1) {
				value := entry[2]
				if value == "" {
					value = entry[3]
				}
				if _, seen := x.assignments[entry[1]]; !seen {
					x.assignments[entry[1]] = value
				}
			}
		}
	}
	return nil
}

func trimURL(v string) string {
	v = strings.TrimRight(v, "'\",;)\\")
	for strings.HasSuffix(v, "]") && strings.Count(v, "[") < strings.Count(v, "]") {
		v = strings.TrimSuffix(v, "]")
	}
	for strings.HasSuffix(v, ")") && strings.Count(v, "(") < strings.Count(v, ")") {
		v = strings.TrimSuffix(v, ")")
	}
	if i := strings.IndexByte(v, '#'); i >= 0 {
		v = v[:i]
	}
	return v
}

func (x *extractor) isEndpoint(p string) bool {
	if assetExt[strings.ToLower(filepath.Ext(p))] || x.routes[p] {
		return false
	}
	lower := strings.ToLower(p)
	for _, prefix := range staticPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return false
		}
	}
	return true
}

func (x *extractor) componentsIn(text, rel string) {
	var doc struct {
		Component       bool              `json:"component"`
		UsingComponents map[string]string `json:"usingComponents"`
	}
	if json.Unmarshal([]byte(text), &doc) != nil {
		return
	}
	if doc.Component {
		x.componentFiles++
	}
	x.useComponents(doc.UsingComponents, rel)
}

func (x *extractor) useComponents(using map[string]string, rel string) {
	for name, path := range using {
		use := x.components[name]
		if use == nil {
			use = &componentUse{path: path, sources: map[string]bool{}}
			x.components[name] = use
		}
		use.count++
		use.sources[rel] = true
	}
}

func (x *extractor) add(m map[string]*candidate, key, file, api, note string) {
	c := m[key]
	if c == nil {
		c = &candidate{sources: map[string]bool{}, api: api, note: note}
		m[key] = c
	}
	c.count++
	if file != "" {
		c.sources[file] = true
	}
}

func (x *extractor) read(path string) string {
	if text, ok := x.texts[path]; ok {
		return text
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		x.texts[path] = ""
		return ""
	}
	x.texts[path] = string(raw[:min(len(raw), maxRead)])
	return x.texts[path]
}

// route normalizes a page path: no leading slash, no file extension.
func route(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "/")
	return strings.TrimSuffix(strings.TrimSuffix(p, ".html"), ".wxml")
}

func (x *extractor) surface() *Surface {
	cfg := &x.config
	pages, subpackages := x.pages, x.subpackages
	s := &Surface{
		SourceDir:           x.dir,
		ScannedFiles:        len(x.files),
		ConfigFile:          x.configFile,
		RequestURLsTotal:    len(x.urls),
		WxAPIURLsTotal:      len(x.wxapi),
		CloudFunctionsTotal: len(x.cloud),
		HostsTotal:          len(x.hosts),
		RelativeURLsTotal:   len(x.relative),
		PagesTotal:          len(pages),
		SubpackagesTotal:    len(subpackages),
		ComponentsTotal:     len(x.components),
		RelatedAppidsTotal:  len(x.appids),
		RequestURLs:         pack(x.urls, x.opts.Offset, x.opts.Limit),
		Hosts:               pack(x.hosts, 0, min(x.opts.Limit, capSmall)),
		RelativeURLs:        pack(x.relative, 0, min(x.opts.Limit, capSmall)),
		WxAPIURLs:           pack(x.wxapi, 0, min(x.opts.Limit, capSmall)),
		CloudFunctions:      pack(x.cloud, 0, min(x.opts.Limit, capSmall)),
		CloudEnv:            sortedKeys(x.envs),
		RelatedAppids:       cut(sortedKeys(x.appids), 40),
		Pages:               cut(pages, x.opts.Limit),
		Subpackages:         cut(subpackages, x.opts.Limit),
		EntryPagePath:       route(cfg.EntryPagePath),
		TabBar:              []TabItem{},
		Components:          x.packComponents(min(x.opts.Limit, capSmall)),
		ComponentFiles:      x.componentFiles,
		Limit:               x.opts.Limit,
		Offset:              x.opts.Offset,
		GradeNote:           "静态命中一律 candidate：源码里出现 URL / callFunction 名不等于接口可达；confirmed 需 NetLog 或 CDP Network 运行期证据",
	}
	for _, item := range cfg.TabBar.List {
		s.TabBar = append(s.TabBar, TabItem{PagePath: route(item.PagePath), Text: item.Text})
	}
	if len(cfg.Plugins) > 0 {
		s.Plugins = cfg.Plugins
	}
	s.WxConfig, s.WxConfigKeys = x.wxConfig()
	if len(x.assignments) > 0 {
		s.WxConfigAssignments = x.assignments
	}
	if x.opts.PageMap {
		s.PageMapDir = x.dir
		s.PageMap = x.pageMap(pages)
		s.PageMapTotal = len(pages)
	}
	return s
}

// computePages lists the app's pages in config order, each with the
// subpackage that holds it, and those subpackages. It also records the routes,
// so the scan can tell page paths from endpoint paths.
func (x *extractor) computePages() ([]Page, []Subpackage) {
	cfg := &x.config
	subs := []Subpackage{}
	roots := map[string]int{}
	for _, group := range [][]subPackageCfg{cfg.SubPackages, cfg.Subpackages} {
		for _, sp := range group {
			root := strings.Trim(sp.Root, "/")
			if root == "" {
				continue
			}
			if i, seen := roots[root]; seen {
				if sp.Name != "" {
					subs[i].Name = sp.Name
				}
				continue
			}
			roots[root] = len(subs)
			subs = append(subs, Subpackage{Root: root, Name: sp.Name})
		}
	}
	x.routes = map[string]bool{}
	titles := map[string]string{}
	for key, page := range cfg.Page {
		if title := strings.TrimSpace(page.Window.NavigationBarTitleText); title != "" {
			titles[route(key)] = title
		}
	}
	entry := route(cfg.EntryPagePath)
	seen := map[string]bool{}
	pages := []Page{}
	add := func(p string) {
		p = route(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		x.routes[p] = true
		page := Page{Route: p, Entry: p == entry, Title: titles[p]}
		longest := ""
		for root := range roots {
			if strings.HasPrefix(p+"/", root+"/") && len(root) > len(longest) {
				longest = root
			}
		}
		if longest != "" {
			page.Package = longest
			subs[roots[longest]].Pages++
		}
		pages = append(pages, page)
	}
	for _, p := range cfg.Pages {
		add(p)
	}
	for _, group := range [][]subPackageCfg{cfg.SubPackages, cfg.Subpackages} {
		for _, sp := range group {
			for _, p := range sp.Pages {
				add(p)
			}
		}
	}
	for i := range pages {
		if pages[i].Title == "" {
			var doc struct {
				Window struct {
					NavigationBarTitleText string `json:"navigationBarTitleText"`
				} `json:"window"`
				NavigationBarTitleText string `json:"navigationBarTitleText"`
			}
			if json.Unmarshal([]byte(x.read(filepath.Join(x.dir, filepath.FromSlash(pages[i].Route)+".json"))), &doc) == nil {
				pages[i].Title = strings.TrimSpace(first(doc.Window.NavigationBarTitleText, doc.NavigationBarTitleText))
			}
		}
	}
	return pages, subs
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (x *extractor) packComponents(n int) [][2]any {
	names := make([]string, 0, len(x.components))
	for name := range x.components {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := x.components[names[i]], x.components[names[j]]
		if a.count != b.count {
			return a.count > b.count
		}
		return names[i] < names[j]
	})
	out := [][2]any{}
	for _, name := range names[:min(n, len(names))] {
		use := x.components[name]
		out = append(out, [2]any{name, map[string]any{"path": use.path, "count": use.count, "sources": sourceList(use.sources, capSource)}})
	}
	return out
}

func (x *extractor) wxConfig() (map[string]any, []string) {
	values := map[string]any{}
	keys := []string{}
	for key, raw := range x.config.raw {
		keys = append(keys, key)
		switch key {
		case "pages", "subPackages", "subpackages", "page":
			continue
		}
		var value any
		if json.Unmarshal(raw, &value) == nil {
			values[key] = value
		}
	}
	slices.Sort(keys)
	return values, keys
}

// pageMap builds route -> handlers / open types / events -> APIs.
func (x *extractor) pageMap(pages []Page) []PageEntry {
	out := []PageEntry{}
	for _, p := range pages[:min(len(pages), capPageMap)] {
		entry := PageEntry{Route: p.Route, Package: p.Package}
		clean := filepath.FromSlash(p.Route)
		dir := filepath.Dir(filepath.Join(x.dir, clean))
		var handlers, openTypes, events, apis, clouds []string
		if text := x.read(filepath.Join(x.dir, clean+".wxml")); text != "" {
			for _, m := range reWXMLBind.FindAllStringSubmatch(text, 40) {
				handlers = append(handlers, m[1])
			}
			for _, m := range reWXMLOpenType.FindAllStringSubmatch(text, 10) {
				openTypes = append(openTypes, m[1])
			}
		} else if text := x.read(filepath.Join(x.dir, clean+".html")); text == "" {
			continue // the package does not hold this page
		}
		logic := x.siblings(dir, func(name string, ext string) bool {
			return ext == ".js" && !strings.Contains(name, "webview") && !strings.HasPrefix(name, "page-frame") && name != "app-wxss.js"
		})
		if p.Package == "" && len(logic) == 0 {
			for _, name := range sharedLogic {
				if path := filepath.Join(x.dir, name); fileExists(path) {
					logic = append(logic, path)
				}
			}
			entry.Shared = len(logic) > 0
		}
		for _, path := range logic {
			info := x.info(path)
			apis, clouds = append(apis, info.apis...), append(clouds, info.clouds...)
		}
		if p.Package != "" {
			for _, path := range x.siblings(dir, func(name string, ext string) bool {
				return ext == ".js" && (strings.Contains(name, "webview") || strings.HasPrefix(name, "page-frame"))
			}) {
				text := x.read(path)
				for _, m := range reCompiledEvent.FindAllStringSubmatch(text, 200) {
					events = append(events, strings.ToLower(m[1]+m[2]))
				}
				for _, m := range reCompiledOpenType.FindAllStringSubmatch(text, 20) {
					openTypes = append(openTypes, m[1])
				}
			}
		}
		entry.Handlers, entry.OpenTypes, entry.Events = uniqueSorted(handlers, 20), uniqueSorted(openTypes, 8), uniqueSorted(events, 16)
		entry.APIs, entry.CloudFuncs = uniqueSorted(x.filterAssets(apis), 20), uniqueSorted(clouds, 10)
		out = append(out, entry)
	}
	return out
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// siblings lists the files directly inside dir that keep returns true for.
func (x *extractor) siblings(dir string, keep func(name, ext string) bool) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := []string{}
	for _, e := range entries {
		if !e.IsDir() && keep(e.Name(), strings.ToLower(filepath.Ext(e.Name()))) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func (x *extractor) filterAssets(values []string) []string {
	out := []string{}
	for _, v := range values {
		if !slices.Contains(assetSuffixes, strings.ToLower(filepath.Ext(v))) {
			out = append(out, v)
		}
	}
	return out
}

// info is what a script holds for the page map, read once per script.
func (x *extractor) info(path string) pageInfo {
	if info, ok := x.jsInfo[path]; ok {
		return info
	}
	text := x.read(path)
	info := pageInfo{}
	for _, m := range reJSURLPath.FindAllStringSubmatch(text, 40) {
		info.apis = append(info.apis, m[1])
	}
	for _, m := range reJSCloudName.FindAllStringSubmatch(text, 15) {
		info.clouds = append(info.clouds, m[1])
	}
	x.jsInfo[path] = info
	return info
}

func uniqueSorted(items []string, capN int) []string {
	if len(items) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, s := range items {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return cut(out, capN)
}

func cut[T any](items []T, n int) []T {
	if n < 0 {
		n = 0
	}
	return items[:min(len(items), n)]
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func sourceList(sources map[string]bool, n int) []string {
	return cut(sortedKeys(sources), n)
}

// pack orders candidates by hit count, then name, and returns rows
// [key, {count, sources[, api][, note]}].
func pack(m map[string]*candidate, skip, n int) [][2]any {
	keys := sortedKeys(m)
	slices.SortStableFunc(keys, func(a, b string) int { return m[b].count - m[a].count })
	out := [][2]any{}
	if skip > len(keys) {
		skip = len(keys)
	}
	for _, key := range cut(keys[skip:], n) {
		c := m[key]
		row := map[string]any{"count": c.count, "sources": sourceList(c.sources, capSource)}
		if c.api != "" {
			row["api"] = c.api
		}
		if c.note != "" {
			row["note"] = c.note
		}
		out = append(out, [2]any{key, row})
	}
	return out
}
