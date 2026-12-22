package core

import "context"

// Both GUI and MCP consume this public projection. A failed sidecar query
// must never silently select the legacy service or cached configuration.
func (s *Service) queryAccountStatus(ctx context.Context) (any, error) {
	var out map[string]any
	result, err := s.dumpAccountForStatus(ctx)
	if err != nil {
		out = s.loginStatusShell(err)
		out["login_service"] = map[string]any{"running": false, "healthy": false}
	} else {
		out = result.(map[string]any)
	}
	if _, ok := out["workspace_id"]; !ok {
		out["workspace_id"] = PublicWorkspaceID(s.Paths.Root)
	}
	projectPublicAccounts(out)
	s.observeAccountStatus(out, "refresh")
	return out, nil
}
