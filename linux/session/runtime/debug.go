package runtime

import (
	"context"
	"errors"

	"wmpf-lab/bridge/cdp"
	"wmpf-lab/session/debug"
)

// The debug tools read the applet's channel through debug.Source.
var _ debug.Source = (*Runtime)(nil)

// Connect returns the bridge connection of the ready applet with the
// WebSocket it answers on and its AppID.
func (r *Runtime) Connect(ctx context.Context) (*cdp.Session, string, string, error) {
	status := r.Status(ctx)
	if !status.Started || !status.Ready {
		return nil, "", "", errors.New("no applet is ready; call launch first")
	}
	conn, err := r.connection(ctx)
	if err != nil {
		return nil, "", "", err
	}
	return conn, r.Websocket(), status.AppID, nil
}

// Websocket is the browser endpoint of the debug bridge, "" while the bridge
// is not running.
func (r *Runtime) Websocket() string {
	_, server := r.shared.current()
	if server == nil {
		return ""
	}
	target := "ws://" + server.CDPAddress() + "/browser"
	if pin := r.pinAppID(); pin != "" {
		target += "?appid=" + pin
	}
	return target
}

// ActiveAppID is the AppID of the started applet, "" when none is.
func (r *Runtime) ActiveAppID() string {
	status := r.Status(context.Background())
	if !status.Started {
		return ""
	}
	return status.AppID
}
