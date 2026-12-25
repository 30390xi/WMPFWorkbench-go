// Port of WMPFWorkbench-go native/internal/core/automation_batch.go's
// summarizeBusinessEndpoints and native/internal/core/automation.go's
// noiseCategory (Apache-2.0). Changes for the Linux runtime: none in behaviour.
package debug

import (
	"net/url"
	"sort"
	"strings"

	"wmpf-lab/session/netdb"
)

var staticNoiseExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".gif": true,
	".svg": true, ".ico": true, ".bmp": true, ".avif": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".css": true, ".mp3": true, ".mp4": true, ".wav": true, ".m4a": true,
}

var analyticsNoiseHosts = []string{
	"badjs.weixinbridge.com",
	"report.weixin.qq.com",
	"api.datanexus.qq.com",
	"aegis.qq.com",
	"beacon.qq.com",
	"h.trace.qq.com",
	"pingjs.qq.com",
	"tcss.qq.com",
	"oth.eve.mdt.qq.com",
	"dp3.qq.com",
	"log.tbs.qq.com",
	"h5.analytics.126.net",
	"hm.baidu.com",
	"mmstat.com",
	"cnzz.com",
	"sensorsdata",
	"growingio.com",
	"umeng.com",
	"wx.qlogo.cn",
	"thirdwx.qlogo.cn",
}

// noiseCategory classifies a request into a human-readable filter bucket
// ("image", "media", "font", "stylesheet", "servicewechat", "analytics",
// "static_asset", or "" for business traffic).
func noiseCategory(rawURL, resourceType string) string {
	rt := strings.ToLower(strings.TrimSpace(resourceType))
	switch rt {
	case "image", "media", "font", "stylesheet":
		return rt
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "servicewechat.com" {
		return "servicewechat"
	}
	for _, nh := range analyticsNoiseHosts {
		if host == nh || strings.HasSuffix(host, "."+nh) || strings.Contains(host, nh) {
			return "analytics"
		}
	}
	pathLower := strings.ToLower(u.Path)
	for ext := range staticNoiseExts {
		if strings.HasSuffix(pathLower, ext) {
			return "static_asset"
		}
	}
	return ""
}

// summarizeBusinessEndpoints groups persisted network records by (method, host,
// path), filtering static assets, analytics telemetry, and non-HTTP/empty URLs
// by default. Invariant: kept + filtered == len(records), and sum(breakdown) == filtered.
func summarizeBusinessEndpoints(records []netdb.Record, includeNoise bool, maxEndpoints int) ([]map[string]any, int, int, map[string]int) {
	if maxEndpoints <= 0 {
		maxEndpoints = 40
	}
	type agg struct {
		method    string
		host      string
		path      string
		reqType   string
		count     int
		statuses  map[int]bool
		sampleID  string
		sampleURL string
	}
	groups := map[string]*agg{}
	order := []string{}
	breakdown := map[string]int{}
	kept := 0
	filtered := 0
	for _, r := range records {
		if r.URL == "" {
			filtered++
			breakdown["empty_or_non_http"]++
			continue
		}
		if !includeNoise {
			if cat := noiseCategory(r.URL, r.ResourceType); cat != "" {
				filtered++
				breakdown[cat]++
				continue
			}
		}
		u, err := url.Parse(r.URL)
		if err != nil || (!includeNoise && (u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "")) {
			filtered++
			breakdown["empty_or_non_http"]++
			continue
		}
		method := strings.ToUpper(strings.TrimSpace(r.Method))
		if method == "" {
			method = "GET"
		}
		host := strings.ToLower(u.Hostname())
		if host == "" {
			host = u.Scheme
		}
		p := u.Path
		if p == "" {
			p = "/"
		}
		key := method + " " + host + p
		g, exists := groups[key]
		if !exists {
			g = &agg{
				method:    method,
				host:      host,
				path:      p,
				reqType:   r.ResourceType,
				statuses:  map[int]bool{},
				sampleID:  r.RequestID,
				sampleURL: r.URL,
			}
			groups[key] = g
			order = append(order, key)
		}
		g.count++
		kept++
		if r.Status > 0 {
			g.statuses[r.Status] = true
		}
		if g.reqType == "" && r.ResourceType != "" {
			g.reqType = r.ResourceType
		}
	}
	sort.Slice(order, func(i, j int) bool {
		gi, gj := groups[order[i]], groups[order[j]]
		if gi.count != gj.count {
			return gi.count > gj.count
		}
		return order[i] < order[j]
	})
	if len(order) > maxEndpoints {
		order = order[:maxEndpoints]
	}
	out := make([]map[string]any, 0, len(order))
	for _, k := range order {
		g := groups[k]
		sts := make([]int, 0, len(g.statuses))
		for st := range g.statuses {
			sts = append(sts, st)
		}
		sort.Ints(sts)
		out = append(out, map[string]any{
			"method":            g.method,
			"host":              g.host,
			"path":              g.path,
			"type":              g.reqType,
			"count":             g.count,
			"statuses":          sts,
			"sample_request_id": g.sampleID,
			"sample_url":        g.sampleURL,
		})
	}
	return out, kept, filtered, breakdown
}
