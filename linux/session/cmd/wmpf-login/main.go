// wmpf-login is a command-line client of the wx-dump account service.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"wmpf-lab/session/account"
	"wmpf-lab/session/bundle"
	"wmpf-lab/session/dumpclient"
	"wmpf-lab/session/login"
	"wmpf-lab/session/profile"
)

func main() {
	var (
		timeout   = flag.Duration("timeout", login.DefaultTimeout, "overall timeout for scanning and confirming")
		imagePath = flag.String("image", "", "path to also save the QR image")
		channel   = flag.String("channel", "pcmgr", "login channel: pcmgr")
		status    = flag.Bool("status", false, "show wx-dump account status")
		accounts  = flag.Bool("accounts", false, "list saved accounts from the wx-dump sidecar")
		keepalive = flag.Bool("keepalive", false, "check and renew the current account session")
		selectRef = flag.String("select", "", "switch the current account (identity or openid)")
		delRef    = flag.String("delete", "", "delete a saved account (identity or openid)")
		port      = flag.Int("port", 8788, "wxapkg-dump sidecar loopback port")
		store     = flag.String("store", "", "wxapkg-dump account directory (default WXAPKG_REMOTE_HOME or ~/.wmpf-lab/wx-dump)")
		wxDump    = flag.String("wx-dump", "", "wxapkg-dump/wx-dump sidecar executable")
		backend   = flag.String("backend", "sidecar", "account backend: sidecar (wx-dump)")
	)
	flag.Parse()
	if *backend != "sidecar" {
		fmt.Fprintln(os.Stderr, "wmpf-login: only -backend=sidecar is supported; remove the old backend flag")
		os.Exit(2)
	}
	if profileDir, derr := profile.Dir(); derr == nil {
		if _, berr := bundle.Install(profileDir); berr != nil {
			fmt.Fprintln(os.Stderr, "wmpf-login: releasing embedded helpers:", berr)
		}
	}

	var err error
	switch {
	case *status:
		err = runStatus(*port, *store, *wxDump)
	case *accounts:
		err = runAccounts(*port, *store, *wxDump)
	case *keepalive:
		err = runKeepAlive(*port, *store, *wxDump)
	case *selectRef != "":
		err = runSelect(*port, *store, *wxDump, *selectRef)
	case *delRef != "":
		err = runDelete(*port, *store, *wxDump, *delRef)
	default:
		err = runSidecar(*channel, *store, *wxDump, *port, *imagePath, *timeout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-login:", err)
		os.Exit(1)
	}
}

func clientFor(port int, store, exe string) *dumpclient.Client {
	storeDir := strings.TrimSpace(store)
	if storeDir == "" {
		storeDir = account.DefaultStoreDir()
	}
	if port < 1 || port > 65535 {
		port = 8788
	}
	return dumpclient.New(dumpclient.Options{
		BaseURL:    fmt.Sprintf("http://127.0.0.1:%d", port),
		ExePath:    strings.TrimSpace(exe),
		RemoteHome: storeDir,
		AutoStart:  true,
	})
}

func runStatus(port int, store, exe string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := clientFor(port, store, exe)
	st, err := loadStatus(ctx, client)
	if err != nil {
		return fmt.Errorf("wx-dump status: %w", err)
	}
	fmt.Printf("sidecar: %s version=%s protocol=%d\n", client.BaseURL(), st.Version, st.Protocol)
	if st.Account != nil && login.PublicChannel(st.Account.Provider, st.Account.ProviderName) {
		fmt.Printf("current: provider=%s identity=%s online=%t\n", st.Account.Provider, st.Account.Ref(), st.Account.Online)
	}
	printAccounts(st)
	return nil
}

func ensureSidecar(ctx context.Context, client *dumpclient.Client) error {
	if client.Reachable(ctx) {
		return nil
	}
	if err := client.Ensure(ctx); err != nil {
		return fmt.Errorf("wxapkg-dump sidecar unavailable: %w", err)
	}
	return nil
}

func printAccounts(st dumpclient.Status) {
	rows := make([]dumpclient.AccountView, 0, len(st.Accounts)+1)
	if st.Account != nil && login.PublicChannel(st.Account.Provider, st.Account.ProviderName) {
		rows = append(rows, *st.Account)
	}
	for _, a := range st.Accounts {
		if !login.PublicChannel(a.Provider, a.ProviderName) || (st.Account != nil && a.Ref() == st.Account.Ref()) {
			continue
		}
		rows = append(rows, a)
	}
	if len(rows) == 0 {
		fmt.Println("accounts: none")
		return
	}
	for _, a := range rows {
		current := a.Current || (st.Account != nil && a.Ref() == st.Account.Ref())
		mark := " "
		if current {
			mark = "*"
		}
		fmt.Printf("%s account: provider=%s identity=%s nickname=%s status=%s online=%t\n",
			mark, a.Provider, a.Ref(), a.NickName, a.Status, a.Online)
	}
}

func loadStatus(ctx context.Context, client *dumpclient.Client) (dumpclient.Status, error) {
	if err := ensureSidecar(ctx, client); err != nil {
		return dumpclient.Status{}, err
	}
	return client.Status(ctx)
}

func runAccounts(port int, store, exe string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := loadStatus(ctx, clientFor(port, store, exe))
	if err != nil {
		return err
	}
	printAccounts(st)
	return nil
}

func runKeepAlive(port int, store, exe string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := clientFor(port, store, exe)
	if err := ensureSidecar(ctx, client); err != nil {
		return err
	}
	if _, err := client.KeepAlive(ctx); err != nil {
		return err
	}
	st, err := client.Status(ctx)
	if err != nil {
		return err
	}
	if st.Account != nil && login.PublicChannel(st.Account.Provider, st.Account.ProviderName) {
		fmt.Printf("keepalive: provider=%s identity=%s nickname=%s online=%t\n",
			st.Account.Provider, st.Account.Ref(), st.Account.NickName, st.Account.Online)
	} else {
		fmt.Println("keepalive: no current account")
	}
	printAccounts(st)
	return nil
}

func runSelect(port int, store, exe, ref string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := clientFor(port, store, exe)
	if err := ensureSidecar(ctx, client); err != nil {
		return err
	}
	if err := client.SelectAccount(ctx, ref); err != nil {
		return err
	}
	st, err := client.Status(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("selected: %s\n", ref)
	printAccounts(st)
	return nil
}

func runDelete(port int, store, exe, ref string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := clientFor(port, store, exe)
	if err := ensureSidecar(ctx, client); err != nil {
		return err
	}
	if err := client.DeleteAccount(ctx, ref); err != nil {
		return err
	}
	fmt.Printf("deleted: %s\n", ref)
	st, err := client.Status(ctx)
	if err != nil {
		return err
	}
	printAccounts(st)
	return nil
}

func runSidecar(channel, store, exe string, port int, imagePath string, timeout time.Duration) error {
	if timeout <= 0 {
		return errors.New("-timeout must be positive")
	}
	if channel != "" && !login.PublicChannel(channel, "") {
		return fmt.Errorf("unsupported channel %q (expected pcmgr)", channel)
	}
	channel = "pcmgr"
	product := channel
	storeDir := strings.TrimSpace(store)
	if storeDir == "" {
		storeDir = account.DefaultStoreDir()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := clientFor(port, storeDir, exe)
	if !client.Reachable(ctx) {
		if err := client.Ensure(ctx); err != nil {
			return fmt.Errorf("wxapkg-dump sidecar unavailable: %w", err)
		}
	}
	if channels, err := client.Channels(ctx); err == nil && len(channels) > 0 {
		found := false
		for _, ch := range channels {
			if strings.EqualFold(ch.ID, channel) && ch.Available {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("wxapkg-dump sidecar does not offer channel %s", channel)
		}
	}
	qr, err := client.LoginQR(ctx, product)
	if err != nil {
		return err
	}
	if img, ok := qrImageBytes(qr.QRImage); ok {
		if imagePath != "" {
			if err := login.WritePrivate(imagePath, img); err != nil {
				return fmt.Errorf("save QR image: %w", err)
			}
			fmt.Printf("QR image saved to %s.\n", imagePath)
		}
		if rendered, rerr := login.RenderImageHalfBlocks(img, useANSI(os.Stdout)); rerr == nil {
			fmt.Print(rendered)
		}
		fmt.Println("Scan with WeChat to confirm the authorization.")
	} else if qr.QRContent != "" {
		fmt.Printf("QR content: %s\n", qr.QRContent)
	} else if qr.QRImage != "" {
		fmt.Printf("QR image: %s\n", qr.QRImage)
	}
	fmt.Printf("channel=%s expires_in=%d\n", channel, qr.ExpiresIn)
	for {
		check, err := client.CheckQR(ctx, qr.SessionID)
		if err != nil {
			if ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return errors.New("QR login timed out")
				}
				return nil
			}
			return err
		}
		switch strings.ToLower(strings.TrimSpace(check.Status)) {
		case "waiting", "pending":
			fmt.Println("status: waiting for scan")
		case "scanned", "authorized":
			fmt.Println("status: scanned, confirm authorization on phone")
		case "confirmed":
			detail := map[string]any{"provider": channel, "identity": check.OpenID, "nickname": check.NickName}
			if st, serr := client.Status(ctx); serr == nil && st.Account != nil {
				detail["provider"] = st.Account.Provider
				detail["identity"] = st.Account.Ref()
				if st.Account.NickName != "" {
					detail["nickname"] = st.Account.NickName
				}
				if st.Account.OpenID != "" {
					detail["openid"] = st.Account.OpenID
				}
			}
			fmt.Printf("saved to wx-dump: provider=%v identity=%v nickname=%v\n", detail["provider"], detail["identity"], detail["nickname"])
			return nil
		case "cancelled":
			return errors.New("QR login cancelled")
		case "expired":
			return errors.New("QR code expired")
		default:
			fmt.Printf("status: %s\n", check.Status)
		}
	}
}

func qrImageBytes(raw string) ([]byte, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "data:image/") {
		if idx := strings.Index(raw, "base64,"); idx >= 0 {
			if data, err := base64.StdEncoding.DecodeString(raw[idx+7:]); err == nil && len(data) > 0 {
				return data, true
			}
		}
		return nil, false
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return nil, false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, false
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		return data, len(data) > 0
	}
	if data, err := base64.StdEncoding.DecodeString(raw); err == nil && len(data) > 0 {
		return data, true
	}
	return nil, false
}

func useANSI(f *os.File) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	fi, err := f.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}
