// Command wmpf-bridge relays Chrome DevTools Protocol traffic between CDP
// clients and the WMPF runtime's private debug channel. Every state change is
// one JSON line on stdout; periodic traffic statistics are omitted unless final.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"wmpf-lab/bridge"
)

func main() {
	targetPort := flag.Int("target-port", 9421, "port the runtime browser process dials (private debug protocol)")
	cdpPort := flag.Int("cdp-port", 62000, "port CDP clients and DevTools connect to")
	listen := flag.String("listen", "127.0.0.1", "address both listeners bind")
	originCheck := flag.Bool("origin-check", true, "require loopback peers and reject cross-site WebSocket origins")
	flag.Parse()
	if err := run(bridge.Options{
		TargetAddr: net.JoinHostPort(*listen, fmt.Sprint(*targetPort)),
		CDPAddr:    net.JoinHostPort(*listen, fmt.Sprint(*cdpPort)),
		Insecure:   !*originCheck,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-bridge:", err)
		os.Exit(1)
	}
}

func run(opts bridge.Options) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	server, err := bridge.Start(ctx, opts, func(event string, fields map[string]any) {
		// bridge.stats fires every 15 s; it is traffic accounting, not a state change.
		if event == "bridge.stats" {
			if final, _ := fields["final"].(bool); !final {
				return
			}
		}
		line := map[string]any{"time": time.Now().Format(time.RFC3339Nano), "event": event}
		for k, v := range fields {
			line[k] = v
		}
		encoded, _ := json.Marshal(line)
		fmt.Println(string(encoded))
	})
	if err != nil {
		return err
	}
	defer server.Close()
	<-ctx.Done()
	return nil
}
