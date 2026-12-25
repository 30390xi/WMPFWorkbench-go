package scan

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Finding is one hit of a rule. Snippet and Match hide the secret: a value
// keeps its first and last characters, the rest is masked.
type Finding struct {
	RuleID      string `json:"rule_id"`
	Rule        string `json:"rule"`
	Severity    string `json:"severity"`
	File        string `json:"file"`
	FileDisplay string `json:"file_display"`
	Line        int    `json:"line"`
	Column      int    `json:"column"`
	Snippet     string `json:"snippet"`
	Match       string `json:"match"`
	SourceType  string `json:"source_type"`
}

type compiled struct {
	rule Rule
	re   *regexp.Regexp
}

// hit is one match on a line, before overlapping ones are dropped.
type hit struct {
	start, end int
	rule       Rule
}

const (
	maxScanFile    = 2 << 20
	maxHitsPerLine = 200
)

var (
	binaryExt = map[string]bool{".wxapkg": true, ".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".ico": true, ".zip": true, ".gz": true, ".exe": true, ".dll": true, ".so": true, ".pak": true, ".ttf": true, ".woff": true, ".woff2": true, ".mp3": true, ".mp4": true, ".pdf": true, ".wasm": true}
	skipDirs  = map[string]bool{".staging": true, ".git": true, "node_modules": true}
)

// scan walks root with the stored, enabled rules and returns the findings,
// worst first.
func (s *Service) scan(ctx context.Context, root string) ([]Finding, int, error) {
	rules, err := s.readRules()
	if err != nil {
		return nil, 0, err
	}
	active := []compiled{}
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		if re, err := regexp.Compile(rule.Pattern); err == nil {
			active = append(active, compiled{rule, re})
		}
	}
	if len(active) == 0 {
		return nil, 0, errors.New("没有启用的扫描规则")
	}
	findings, files := []Finding{}, 0
	err = filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		switch {
		case err != nil:
			if path == root {
				return err
			}
			return nil
		case e.IsDir():
			if skipDirs[e.Name()] {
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
		if err != nil || st.Size() > maxScanFile || binaryExt[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil || bytes.IndexByte(raw[:min(len(raw), 2048)], 0) >= 0 {
			return nil
		}
		files++
		findings = append(findings, scanText(root, path, string(raw), active)...)
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	slices.SortStableFunc(findings, func(a, b Finding) int {
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra - rb
		}
		if c := strings.Compare(a.FileDisplay, b.FileDisplay); c != 0 {
			return c
		}
		return a.Line - b.Line
	})
	return findings, files, nil
}

// scanText applies the rules to one file. On a line, hits that overlap an
// earlier, worse one are dropped, and every remaining secret of the line is
// masked in the snippets.
func scanText(root, path, text string, rules []compiled) []Finding {
	out := []Finding{}
	display := displayPath(root, path)
	for lineNo, line := range strings.Split(text, "\n") {
		hits := []hit{}
		for _, c := range rules {
			for _, loc := range c.re.FindAllStringIndex(line, maxHitsPerLine) {
				if needsSecretValidation(c.rule.ID) && isNoiseSecret(line[loc[0]:loc[1]]) {
					continue
				}
				hits = append(hits, hit{loc[0], loc[1], c.rule})
			}
		}
		if len(hits) == 0 {
			continue
		}
		slices.SortStableFunc(hits, func(a, b hit) int {
			if ra, rb := severityRank(a.rule.Severity), severityRank(b.rule.Severity); ra != rb {
				return ra - rb
			}
			return a.start - b.start
		})
		masked := maskSpans(line, hits)
		kept := []hit{}
		for _, h := range hits {
			if slices.ContainsFunc(kept, func(k hit) bool { return h.start < k.end && h.end > k.start }) {
				continue
			}
			kept = append(kept, h)
		}
		for _, h := range kept {
			out = append(out, Finding{
				RuleID: h.rule.ID, Rule: h.rule.Name, Severity: h.rule.Severity,
				File: path, FileDisplay: display, Line: lineNo + 1, Column: h.start + 1,
				Snippet: snippetAround(masked, h.start, h.end), Match: mask(line[h.start:h.end]),
				SourceType: "source",
			})
		}
	}
	return out
}

func needsSecretValidation(rule string) bool {
	switch rule {
	case "secret-assignment", "private-token-field", "bearer", "basic-auth":
		return true
	}
	return false
}

// secretValue is the value of an assignment-shaped match.
func secretValue(match string) string {
	i := strings.IndexAny(match, ":=")
	if i < 0 {
		return ""
	}
	return strings.Trim(strings.TrimSpace(match[i+1:]), `"'`)
}

// isNoiseSecret reports whether an assignment-shaped match holds a path, a
// URL, a placeholder or a literal instead of a secret.
func isNoiseSecret(match string) bool {
	value := secretValue(match)
	if len(value) < 8 {
		return true
	}
	lower := strings.ToLower(value)
	for _, prefix := range []string{"/", "./", "../", "http://", "https://", "data:", "wx.", "#", "$", "{", "[", "("} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	switch lower {
	case "null", "undefined", "true", "false", "0", "none":
		return true
	}
	return false
}

func snippetAround(line string, start, end int) string {
	const pad = 70
	left, right := max(0, start-pad), min(len(line), end+pad)
	out := strings.TrimSpace(line[left:right])
	if left > 0 {
		out = "…" + out
	}
	if right < len(line) {
		out += "…"
	}
	return out
}

func severityRank(value string) int {
	switch value {
	case "high":
		return 0
	case "medium":
		return 1
	case "low":
		return 2
	}
	return 3
}

func displayPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

// mask hides the secret of a match. For an assignment it masks the value and
// keeps the key, so the line stays readable.
func mask(match string) string {
	i := strings.IndexAny(match, ":=")
	if i < 0 || i+1 >= len(match) {
		return maskToken(match)
	}
	value := match[i+1:]
	trimmed := strings.TrimLeft(value, " \t")
	lead := value[:len(value)-len(trimmed)]
	quote := ""
	if len(trimmed) >= 2 && (trimmed[0] == '"' || trimmed[0] == '\'') && trimmed[len(trimmed)-1] == trimmed[0] {
		quote, trimmed = trimmed[:1], trimmed[1:len(trimmed)-1]
	}
	if trimmed == "" {
		return match
	}
	return match[:i+1] + lead + quote + maskToken(trimmed) + quote
}

// maskToken keeps the first and last characters of a token; an email keeps its
// domain. The length never changes.
func maskToken(v string) string {
	n := len(v)
	if at := strings.LastIndexByte(v, '@'); at > 0 && at < n-1 {
		return maskToken(v[:at]) + v[at:]
	}
	keep := 4
	if n < 16 {
		keep = 2
	}
	if n < 2*keep+2 {
		return strings.Repeat("*", n)
	}
	return v[:keep] + strings.Repeat("*", n-2*keep) + v[n-keep:]
}

// maskSpans masks every hit of the line; hits that overlap an earlier one are
// already covered by it.
func maskSpans(line string, hits []hit) string {
	ordered := slices.Clone(hits)
	slices.SortStableFunc(ordered, func(a, b hit) int { return a.start - b.start })
	var out strings.Builder
	last := 0
	for _, h := range ordered {
		if h.start < last {
			continue
		}
		out.WriteString(line[last:h.start])
		out.WriteString(mask(line[h.start:h.end]))
		last = h.end
	}
	out.WriteString(line[last:])
	return out.String()
}
