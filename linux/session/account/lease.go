package account

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"wmpf-lab/session/dumpclient"
)

// LoadFromLease converts one redeemed launch lease into the account shape the
// launch and runtime packages consume. The lease carries the selection
// revision it was bound to, which becomes the account path used for host
// reuse checks.
func LoadFromLease(lease dumpclient.LaunchContext) (*Account, error) {
	raw, err := json.Marshal(lease.Account)
	if err != nil {
		return nil, err
	}
	var rec rawAccount
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rec.Identity) == "" {
		rec.Identity = lease.Identity
	}
	if strings.TrimSpace(rec.Provider) == "" {
		rec.Provider = lease.Provider
	}
	revision := strings.TrimSpace(lease.SelectionRevision)
	return fromRaw("lease:"+revision, rec)
}

// LoadForService obtains a one-time launch lease from the wx-dump service and
// converts it. accountID is an assertion against the selected account, never a
// request to load another stored copy.
func LoadForService(ctx context.Context, client *dumpclient.Client, accountID string) (*Account, error) {
	if client == nil {
		return nil, errors.New("no wx-dump service client configured")
	}
	lease, err := client.AcquireLaunchLease(ctx)
	if err != nil {
		return nil, err
	}
	acct, err := LoadFromLease(lease)
	if err != nil {
		return nil, err
	}
	if id := strings.TrimSpace(accountID); id != "" && !acct.matches(id) {
		return nil, errors.New("requested account is not selected in wx-dump")
	}
	return acct, nil
}
