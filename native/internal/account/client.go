package account

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
	"wmpfworkbench/internal/config"
)

type Client struct {
	Config *config.Store
}

type Session struct {
	Cookie                          string
	Pairs                           map[string]string
	SDKToken, SDKScope, LoginBuffer string
}

func HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func New(cfg *config.Store) *Client {
	return &Client{Config: cfg}
}

func Percent(value string) string {
	var b strings.Builder
	const alphabet = "0123456789ABCDEF"
	for _, c := range []byte(value) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.~", rune(c)) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(alphabet[c>>4])
			b.WriteByte(alphabet[c&15])
		}
	}
	return b.String()
}
func text(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}
func (c *Client) AccountKey(ctx context.Context) string {
	if c == nil {
		return ""
	}
	if env, creds, err := readDumpAccount(c.Config); err == nil {
		if id := strings.TrimSpace(text(creds["openid"])); id != "" {
			return id
		}
		if acc, ok := env["account"].(map[string]any); ok {
			if id := strings.TrimSpace(text(acc["openid"])); id != "" {
				return id
			}
			if id := strings.TrimSpace(text(acc["id"])); id != "" {
				return id
			}
		}
	}
	return ""
}

func (c *Client) Session(ctx context.Context) (Session, error) {
	return c.SessionFor(ctx, "")
}

func (c *Client) SessionFor(ctx context.Context, accountID string) (Session, error) {
	return c.dumpSessionFor(ctx, accountID)
}
