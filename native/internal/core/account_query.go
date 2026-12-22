package core

import (
	"context"

	"wmpfworkbench/internal/config"
)

// Both GUI and MCP consume this public projection. A failed sidecar query
// must never silently select the legacy service or cached configuration.
func (s *Service) queryAccountStatus(ctx context.Context) (any, error) {
	cfg, err := s.Config.Read()
	if err != nil {
		out := s.loginStatusShell(err)
		out["login_service"] = map[string]any{"running": false, "healthy": false}
		out["workspace_id"] = PublicWorkspaceID(s.Paths.Root)
		projectPublicAccounts(out)
		s.observeAccountStatus(out, "refresh")
		return out, nil
	}
	var out map[string]any
	if config.LoginMode(cfg) == config.LoginModeLegacy {
		out = s.legacyAccountStatus(ctx)
	} else {
		result, err := s.dumpAccountForStatus(ctx)
		if err != nil {
			out = s.loginStatusShell(err)
			out["login_service"] = map[string]any{"running": false, "healthy": false}
		} else {
			out = result.(map[string]any)
		}
	}
	if _, ok := out["workspace_id"]; !ok {
		out["workspace_id"] = PublicWorkspaceID(s.Paths.Root)
	}
	projectPublicAccounts(out)
	s.observeAccountStatus(out, "refresh")
	return out, nil
}

func (s *Service) legacyAccountStatus(ctx context.Context) map[string]any {
	out := map[string]any{"accounts": []any{}}
	if s.LoginSvc != nil {
		status := s.LoginSvc.Status(ctx)
		out["login_service"] = map[string]any{
			"running": status.Running, "healthy": status.Healthy,
			"url": status.URL, "error": status.Error,
		}
	}
	if s.Account == nil {
		out["error"] = "账号服务未初始化"
		return out
	}
	accounts, err := s.Account.Request(ctx, "/accounts", "GET", nil)
	if err != nil {
		out["error"] = err.Error()
	} else {
		out["accounts"] = accounts
	}
	return out
}
