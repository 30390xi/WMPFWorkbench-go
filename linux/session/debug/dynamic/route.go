package dynamic

import (
	"context"
	"regexp"
)

var routeCategoryPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"auth", regexp.MustCompile(`(?i)(login|auth|register|sign)`)},
	{"payment", regexp.MustCompile(`(?i)(pay|payment|wallet|refund)`)},
	{"order", regexp.MustCompile(`(?i)(order|trade|cart|checkout)`)},
	{"detail", regexp.MustCompile(`(?i)(detail|info|article|goods)`)},
	{"user", regexp.MustCompile(`(?i)(user|profile|account|mine)`)},
	{"setting", regexp.MustCompile(`(?i)(setting|config|about|help)`)},
	{"form", regexp.MustCompile(`(?i)(form|edit|submit|create)`)},
	{"list", regexp.MustCompile(`(?i)(list|search|result|catalog)`)},
	{"home", regexp.MustCompile(`(?i)(index|home|main)`)},
}

func classifyRoute(path string) string {
	for _, item := range routeCategoryPatterns {
		if item.re.MatchString(path) {
			return item.name
		}
	}
	return "other"
}

// routeListExpr reads the applet's own page manifest from every frame. On the
// Linux runtime __wxConfig lives in the app-service frame (iframe[name=app]),
// so the walk visits nested frames like the wxapi/cloud hooks do.
const routeListExpr = `(() => {
  const results = [];
  const visit = w => {
    try {
      const cfg = w && w.__wxConfig;
      if (cfg) {
        const appid = cfg.accountInfo && cfg.accountInfo.appId || cfg.appid || '';
        const add = path => { if (path && typeof path === 'string') results.push({appid:appid, path:path, category:''}); };
        (cfg.pages || []).forEach(add);
        (cfg.subPackages || cfg.subpackages || []).forEach(p => {
          const root = (p && p.root || '').replace(/\/$/, '');
          (p && p.pages || []).forEach(page => add(root + '/' + page));
        });
      }
    } catch (e) {}
    try {
      const frames = w && w.document ? w.document.querySelectorAll('iframe') : [];
      for (const frame of frames) visit(frame.contentWindow);
    } catch (e) {}
  };
  visit(window);
  const unique = {};
  results.forEach(r => { unique[r.path] = r; });
  return Object.keys(unique).sort().map(k => unique[k]);
})();`

func (m *Manager) RouteList(ctx context.Context) (any, error) {
	value, err := m.Eval(ctx, routeListExpr)
	if err != nil {
		return nil, err
	}
	rows, _ := value.([]any)
	out := []any{}
	for _, item := range rows {
		row, ok := item.(map[string]any)
		if !ok {
			continue
		}
		path, _ := row["path"].(string)
		row["category"] = classifyRoute(path)
		out = append(out, row)
	}
	return map[string]any{"routes": out}, nil
}
