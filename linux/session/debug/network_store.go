package debug

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug/cdpkit"
	"wmpf-lab/session/netdb"
)

const networkMaxRequests = 50000

// networkStore lazily opens the SQLite recorder under <stateDir>/network.
// The store stays open across applet relaunches so history remains queryable.
func (s *Service) networkStore() *netdb.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.netDB != nil {
		return s.netDB
	}
	dir := s.netDir
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "wmpf-debug", "network")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	store, err := netdb.Open(filepath.Join(dir, "network.db"))
	if err != nil {
		return nil
	}
	s.netDB = store
	go maintainNetworkStore(store)
	return store
}

// maintainNetworkStore bounds capture data the same way the reference does:
// drop records older than seven days and keep at most 50000 rows, rechecked
// hourly. Search results are kept for one day.
func maintainNetworkStore(store *netdb.Store) {
	prune := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = store.Cleanup(ctx, time.Now().Add(-7*24*time.Hour))
		_ = store.CleanupWSFrames(ctx, time.Now().Add(-7*24*time.Hour))
		_ = store.CleanupSearchCache(ctx, time.Now().Add(-24*time.Hour))
		_, _ = store.TrimToLimit(ctx, networkMaxRequests)
	}
	prune()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		prune()
	}
}

func (s *Service) networkHandler(ctx context.Context, raw json.RawMessage) (any, error) {
	args, err := cdpkit.Args(raw)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	n := s.net
	s.mu.Unlock()
	if n == nil {
		return map[string]any{"ok": false, "error": "网络工具未初始化"}, nil
	}
	return n.Call(ctx, s, args)
}

// startNetworkCapture enables the CDP Network domain and binds the event
// listener right after an applet becomes ready, so traffic is recorded by
// default without asking the client to call network first.
func (s *Service) startNetworkCapture(ctx context.Context, conn *cdp.Session) {
	if s == nil || conn == nil {
		return
	}
	s.mu.Lock()
	n := s.net
	s.mu.Unlock()
	if n == nil {
		return
	}
	store := s.networkStore()
	if store == nil {
		return
	}
	appid := ""
	if s.source != nil {
		appid = s.source.ActiveAppID()
	}
	n.bind(ctx, conn, s, store, appid, appid)
	_ = n.ensureEnabled(ctx, s)
}
