package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"wmpf-lab/session/toolkit"
)

// ResolveTool reports local package metadata without refreshing the index.
func (s *Service) ResolveTool() toolkit.Tool {
	return toolkit.Tool{
		Name:        "package.resolve",
		Description: "只读查询本机小程序包元数据。省略 appid 时使用活动会话。versions 列出本机所有版本，包列表和统计按指定版本筛选。indexed 表示当前配置的已有索引中包含该应用。",
		Schema:      `{"type":"object","additionalProperties":false,"properties":{"appid":{"type":"string","title":"AppID","pattern":"^wx[0-9a-f]{16}$"},"session_id":{"type":"string","title":"会话 ID","minLength":1},"version":{"type":"string","title":"包版本","minLength":1}}}`,
		Call:        s.handleResolve,
	}
}

// Keep the response independent of Package, which contains account paths,
// filenames and raw header information.
type resolvedPackage struct {
	Version   string `json:"version"`
	Kind      string `json:"kind"`
	Bytes     int64  `json:"bytes"`
	Encrypted *bool  `json:"encrypted"`
}

func (s *Service) handleResolve(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		DetailParams
		Version *string `json:"version"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	version := ""
	if args.Version != nil {
		version = strings.TrimSpace(*args.Version)
		if version == "" || version == "." || version == ".." || strings.ContainsAny(version, `/\`) {
			return nil, errors.New("version 必须是包版本号")
		}
	}
	id := strings.TrimSpace(args.AppID)
	session := strings.TrimSpace(args.SessionID)
	if args.SessionID != "" && session == "" {
		return nil, errors.New("session_id 不能为空")
	}
	active := ""
	if s.ActiveAppID != nil {
		active = strings.TrimSpace(s.ActiveAppID(ctx, session))
	}
	if session != "" && active == "" {
		return nil, errors.New("指定会话不可用")
	}
	if id == "" {
		id = active
	} else if active != "" && id != active {
		return nil, errors.New("appid 与活动会话不匹配")
	}
	if !ValidAppID(id) {
		return nil, errors.New("请提供有效的 appid 或使用活动会话")
	}

	pkgs, err := s.Local.ListPackages(ctx, id)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("无法读取本机包元数据")
	}
	versions := []string{}
	packages := []resolvedPackage{}
	var totalBytes int64
	// ListPackages sorts by version and includes packages beyond the index cap.
	for i := range pkgs {
		p := &pkgs[i]
		if len(versions) == 0 || versions[len(versions)-1] != p.Version {
			versions = append(versions, p.Version)
		}
		if version != "" && p.Version != version {
			continue
		}
		item := resolvedPackage{Version: p.Version, Kind: p.Kind, Bytes: p.Bytes}
		if p.Format != "unknown" {
			item.Encrypted = &p.Encrypted
		}
		packages = append(packages, item)
		totalBytes += p.Bytes
	}
	status := "resolved"
	if len(pkgs) == 0 {
		status = "no_package"
	} else if len(packages) == 0 {
		status = "version_not_found"
	}
	return map[string]any{
		"appid":         id,
		"status":        status,
		"indexed":       s.Local.hasIndexedApp(id),
		"versions":      versions,
		"packages":      packages,
		"package_count": len(packages),
		"total_bytes":   totalBytes,
	}, nil
}

func (l *Local) hasIndexedApp(id string) bool {
	// Get would rebuild and persist a missing or foreign profile's index.
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.readExistingLocked()[id]
	return ok
}
