package catalog

import (
	"context"
	"errors"
	"fmt"

	"wmpf-lab/session/account"
	"wmpf-lab/session/dumpclient"
	"wmpf-lab/session/launch"
)

// AccountSessionProvider reads the active wx-dump account.json on each call so
// rotations and account switches are visible without restarting the server.
// Missing or invalid mirrors must never fall back to another login.
func AccountSessionProvider(store string) SessionProvider {
	return SessionProviderFunc(func(ctx context.Context) (*launch.Session, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if store == "" {
			return nil, errors.New("wx-dump account store is not configured")
		}
		acct, err := account.Load(store)
		if err != nil {
			return nil, fmt.Errorf("wx-dump: %w", err)
		}
		session := launch.SessionFromAccount(acct)
		return &session, nil
	})
}

// ServiceSessionProvider obtains the session from a one-time launch lease on
// the wx-dump service. It never reads account.json, so rotations and account
// switches are driven solely by the service.
func ServiceSessionProvider(client *dumpclient.Client) SessionProvider {
	return SessionProviderFunc(func(ctx context.Context) (*launch.Session, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		acct, err := account.LoadForService(ctx, client, "")
		if err != nil {
			return nil, fmt.Errorf("wx-dump: %w", err)
		}
		session := launch.SessionFromAccount(acct)
		return &session, nil
	})
}
