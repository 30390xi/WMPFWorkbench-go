// wmpf-launch writes a launch config for the wx-dump selection and prints public metadata.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"wmpf-lab/session/account"
	"wmpf-lab/session/launch"
)

func main() {
	var (
		store     = flag.String("store", "", "wxapkg-dump account directory containing account.json")
		accountID = flag.String("account", "", "require this identity/openid to be selected in wx-dump")
		appID     = flag.String("appid", "", "target mini-program appid (required)")
		entry     = flag.String("entry", "", "optional mini-program entry path")
		outPath   = flag.String("out", "", "output file for launch configuration bytes (required)")
		timeout   = flag.Duration("timeout", 2*time.Minute, "overall timeout for minting")
	)
	flag.Parse()
	err := runAccount(*store, *accountID, *appID, *entry, *outPath, *timeout, launch.New(), os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wmpf-launch:", err)
		os.Exit(1)
	}
}

func runAccount(store, accountID, appID, entry, outPath string, timeout time.Duration, client *launch.Client, stdout io.Writer) error {
	if store == "" {
		store = account.DefaultStoreDir()
	}
	if appID == "" || outPath == "" {
		return errors.New("-appid and -out are required")
	}
	if timeout <= 0 {
		return errors.New("-timeout must be positive")
	}
	acct, err := account.LoadFor(store, accountID)
	if err != nil {
		return fmt.Errorf("read account: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := client.MintLaunchForAccount(ctx, acct, appID, entry)
	if err != nil {
		return err
	}
	if err := writeConfigFile(outPath, res.Config); err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(res.Meta)
}

func writeConfigFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".wmpf-launch-*")
	if err != nil {
		return fmt.Errorf("create temp output file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set output permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write output: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close output: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename output: %w", err)
	}
	cleanup = false
	return nil
}
