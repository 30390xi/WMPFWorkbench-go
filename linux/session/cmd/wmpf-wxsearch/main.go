// wmpf-wxsearch runs the WeChat-native mini-program search once and prints
// one JSON line. By default it forwards to the external wx-search sidecar,
// which reads the wxapkg-dump account store (account.json):
//
//	wmpf-wxsearch --store ~/.wmpf-lab/wx-dump --keyword 记账 --limit 5
//
// Exit code 0 when the search answered, 1 otherwise, 2 for a usage error.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"wmpf-lab/session/catalog"
)

type options struct {
	keyword    string
	limit      int
	appID      string
	serviceURL string
	exe        string

	noRefresh bool

	parse string
}

type row struct {
	AppID    string `json:"appid"`
	Name     string `json:"name"`
	Username string `json:"username,omitempty"`
	Desc     string `json:"desc,omitempty"`
	Icon     string `json:"icon,omitempty"`
	Refer    string `json:"refer,omitempty"`
}

// output is the single line the legacy tool prints; ok is false and error set
// when the search did not answer.
type output struct {
	OK      bool   `json:"ok"`
	Source  string `json:"source,omitempty"`
	Keyword string `json:"keyword,omitempty"`
	Count   int    `json:"count,omitempty"`
	Items   []row  `json:"items,omitempty"`

	Error string `json:"error,omitempty"`
}

func main() {
	var opts options
	flag.StringVar(&opts.keyword, "keyword", "", "what to search for")
	flag.IntVar(&opts.limit, "limit", 50, "rows to return, 1-50")
	flag.StringVar(&opts.appID, "appid", "", "mini-program whose transfer carries the search")
	flag.StringVar(&opts.serviceURL, "service-url", "", "wx-dump service URL (default WX_DUMP_URL or http://127.0.0.1:8787)")
	flag.StringVar(&opts.exe, "exe", "", "wx-search executable (default: WMPF_WX_SEARCH or discovered)")

	flag.BoolVar(&opts.noRefresh, "no-refresh", false, "forward --no-refresh: never refresh an expired session")

	flag.StringVar(&opts.parse, "parse", "", "decode a dumped answer offline instead of searching (needs --keyword)")

	flag.Parse()

	if opts.parse == "" {
		os.Exit(runExternal(opts))
	}

	out, err := parseOffline(opts)
	if err != nil && out == nil {
		out = &output{Error: err.Error()}
	}
	var line bytes.Buffer
	encoder := json.NewEncoder(&line)
	encoder.SetEscapeHTML(false)
	if encodeErr := encoder.Encode(out); encodeErr != nil {
		fmt.Fprintln(os.Stderr, "wmpf-wxsearch:", encodeErr)
		os.Exit(1)
	}
	os.Stdout.Write(bytes.TrimRight(line.Bytes(), "\n"))
	os.Stdout.Write([]byte{'\n'})
	if err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-wxsearch:", err)
		os.Exit(1)
	}
}

func emitError(stage, msg string) {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(map[string]any{"ok": false, "source": "wechat", "stage": stage, "error": msg})
}

// runExternal forwards the invocation to the wx-search sidecar and returns
// its exit code (0 success, 1 search failure, 2 usage/discovery failure).
func runExternal(opts options) int {
	keyword := strings.TrimSpace(opts.keyword)
	if keyword == "" {
		fmt.Fprintln(os.Stderr, "wmpf-wxsearch: --keyword is required")
		return 2
	}
	if strings.HasPrefix(keyword, "-") {
		fmt.Fprintln(os.Stderr, "wmpf-wxsearch: --keyword must not start with '-'")
		return 2
	}
	if opts.limit < 1 || opts.limit > 50 {
		fmt.Fprintln(os.Stderr, "wmpf-wxsearch: --limit must be 1-50")
		return 2
	}
	serviceURL := strings.TrimSpace(opts.serviceURL)
	if serviceURL == "" {
		serviceURL = strings.TrimSpace(os.Getenv("WX_DUMP_URL"))
	}
	if serviceURL == "" {
		serviceURL = "http://127.0.0.1:8787"
	}
	exe := strings.TrimSpace(opts.exe)
	if exe == "" {
		exe = catalog.LocateWXSearch("")
	}
	if exe == "" {
		emitError("exec", "微信搜索不可用：本机未安装 wx-search，可用 --exe 或 WMPF_WX_SEARCH 指定")
		return 1
	}
	args := []string{"--service-url", serviceURL, "--keyword", keyword, "--limit", strconv.Itoa(opts.limit), "--json"}
	if appid := strings.TrimSpace(opts.appID); appid != "" {
		if strings.HasPrefix(appid, "-") {
			fmt.Fprintln(os.Stderr, "wmpf-wxsearch: --appid is invalid")
			return 2
		}
		args = append(args, "--appid", appid)
	}
	if opts.noRefresh {
		args = append(args, "--no-refresh")
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), "WX_DUMP_URL="+serviceURL)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		emitError("exec", "wx-search 执行失败: "+err.Error())
		return 1
	}
	return 0
}

func parseOffline(opts options) (*output, error) {
	if opts.keyword == "" {
		return nil, fmt.Errorf("--keyword is required")
	}
	if opts.limit < 1 || opts.limit > 50 {
		return nil, fmt.Errorf("--limit must be 1-50, got %d", opts.limit)
	}
	out := &output{OK: true, Source: "wechat", Keyword: opts.keyword, Items: []row{}}
	raw, err := os.ReadFile(opts.parse)
	if err != nil {
		return nil, err
	}
	result, err := catalog.ParseWeChatSearch(raw, opts.keyword)
	if err != nil {
		return nil, err
	}
	out.Items = rows(result.Applets, opts.limit)
	out.Count = len(out.Items)
	return out, nil

}

func rows(applets []catalog.WechatApplet, limit int) []row {
	out := make([]row, 0, min(len(applets), limit))
	for _, app := range applets {
		if len(out) == limit {
			break
		}
		out = append(out, row{AppID: app.AppID, Name: app.Name, Username: app.Username, Desc: app.Desc, Icon: app.Icon, Refer: app.Refer})
	}
	return out
}
