// Ported from WMPFWorkbench-go (https://github.com/yiyihuohuo/WMPFWorkbench-go,
// commit a43b771af2b3f38f76af7a4b5a58b5eb8aa00174), native/internal/launch/inputs.go.
// Modified: standalone package decoupled from workbench config/app/cache/publishing;
// returns launch configuration bytes and metadata directly.
// Copyright 2026 Huo. Licensed under the Apache License, Version 2.0.

// Package launch mints wmpf.LaunchConfig protobuf envelopes and one-time login
// buffers from the YingYongBao (Tencent App Store) endpoints without logging
// cookies, tokens, or tickets.
package launch

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultEndpoint is the production YingYongBao access host.
	DefaultEndpoint = "https://yybadaccess.3g.qq.com"

	pathAppDetail     = "/pc_yyb_client/pcyyb_get_app_detail"
	pathEncryptLaunch = "/v3/pcyyb_encrypt_wx_mini_program_launch_param"
	pathLoginBuffer   = "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth"
	pathRefreshToken  = "/pc_yyb/pcyyb_refresh_token"

	businessMain = "pc_yyb"
	businessAuth = "pc_yyb_auth"

	// Signing constants copied from the reference implementation.
	encryptAccessKey  = "84e752c6ed95c057"
	encryptAccessSalt = "df683a7f1c814b4f"
	authAccessKey     = "wgrdg373hy26ww2"

	yybOrigin             = "https://pc.yyb.qq.com"
	yybReferer            = "https://pc.yyb.qq.com/"
	yybUserAgent          = "Mozilla/5.0"
	hostScene             = "2100100018"
	hostAppID             = "wxd44977328b36e647"
	launchConfigExtraJSON = `{"require_hwnd_notify":true}`
	requiredPCSDKScope    = "snsapi_runtime_pcsdk"
	defaultDeviceKey      = "default"

	maxEntryBytes         = 4096
	maxEnvelopeFieldBytes = 4 << 20
	maxPostResponseBytes  = 16 << 20
	maxRefreshRespBytes   = 1 << 20
	maxPostAttempts       = 4

	// PC Manager native channel (RSA bootstrap + AES-GCM envelope).
	pcmgrNativeURL       = "http://conna.gj.qq.com/"
	pcmgrPacketHeader    = 56
	pcmgrInnerHeader     = 64
	pcmgrCmdBootstrap    = 395
	pcmgrCmdLoginBuffer  = 20138
	pcmgrCmdLaunchData   = 20158
	pcmgrService         = "thisisjustatestaccount"
	pcmgrProductVersion  = 30865
	pcmgrTicketHostAppID = "wx5cd60c5d4817a188"
)

var (
	appIDPattern      = regexp.MustCompile(`^wx[0-9a-f]{16}$`)
	defaultBackoffs   = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 800 * time.Millisecond}
	defaultHTTPClient = newLaunchHTTPClient()
)

// Session carries the account credentials required by the app-store endpoints.
// Callers map their own login state into this struct so package launch remains
// independent of any account store or login package.
type Session struct {
	Cookie       string // Cookie header sent to app-store endpoints
	GUID         string // Ual-Access-Guid header and env_info.guid
	OpenID       string // Ual-Access-Openid header and refresh userInfo.openId
	DeviceKey    string // user_id for login_buffer ("default" when empty)
	AccessToken  string // PCSDK access token (wxapp_accesstoken when present, else accesstoken)
	RefreshToken string // refresh token used to renew an expired access token
	LoginType    string // login type for refresh (e.g. "WX")
	Scope        string // PCSDK scope (must include "snsapi_runtime_pcsdk")
	LoginBuffer  string // optional pre-minted base64 login ticket

	// PC Manager (pcmgr) credentials. Its launch data is minted on the native
	// command channel (20158), not the App Store HTTP endpoint.
	Provider      string
	AccountID     int64
	LoginKey      string
	ClientGUID    string
	PcmgrEndpoint string
}

// Envelope holds the four encrypted launch-parameter strings returned by
// /v3/pcyyb_encrypt_wx_mini_program_launch_param.
type Envelope struct {
	IV        string
	Data      string
	Timestamp string
	AuthTag   string
}

// Listing describes an app's YingYongBao catalog state.
type Listing struct {
	AppID    string
	AppName  string
	GameType int
	Status   int
	Listed   bool
	State    string // "listed", "unlisted", "unsupported", or "invalid"
	Reason   string
	Detail   map[string]any
}

// Metadata describes a minted launch configuration without carrying secrets.
type Metadata struct {
	AppID        string `json:"appid"`
	AppName      string `json:"app_name"`
	GameType     int    `json:"game_type"`
	ListingState string `json:"listing_state"`
	EntryEmpty   bool   `json:"entry_empty"`
	MintedAt     string `json:"minted_at"`
	ConfigBytes  int    `json:"cfg_bytes"`
	Field27Bytes int    `json:"f27_bytes"`
	ConfigSHA256 string `json:"cfg_sha256"`
	Provider     string `json:"provider,omitempty"`
}

// Result is the output of Client.Mint: raw wmpf.LaunchConfig protobuf bytes,
// the inner field-27 envelope bytes, secret-free metadata, and the (possibly
// token-refreshed) session.
type Result struct {
	Config    []byte
	Field27   []byte
	Meta      Metadata
	Session   Session
	Refreshed bool
}

// BufferResult is the output of Client.MintBuffer.
type BufferResult struct {
	LoginBuffer string
	LoginSHA256 string
	Session     Session
	Refreshed   bool
}

// VendorError reports a non-zero business status returned by an app-store endpoint.
type VendorError struct {
	Path    string
	Code    string
	Ret     int
	Message string
}

func (e *VendorError) Error() string {
	if e.Ret != 0 {
		return fmt.Sprintf("launch service rejected request (ret=%d, code=%s, path=%s, msg=%s)", e.Ret, e.Code, e.Path, e.Message)
	}
	return fmt.Sprintf("launch service rejected request (code=%s, path=%s, msg=%s)", e.Code, e.Path, e.Message)
}

// Option configures a Client constructed with New.
type Option func(*Client)

// WithEndpoint overrides the default YingYongBao base URL.
func WithEndpoint(endpoint string) Option {
	return func(c *Client) {
		c.Endpoint = endpoint
	}
}

// WithHTTPClient overrides the default HTTP client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		c.HTTP = hc
	}
}

// Client calls the YingYongBao endpoints to inspect app listings, mint launch
// configurations, refresh access tokens, and fetch one-time login buffers.
type Client struct {
	HTTP          *http.Client
	Endpoint      string
	PcmgrEndpoint string

	// Optional hooks for deterministic offline tests; nil in production.
	now       func() time.Time
	nextNonce func() (string, error)
	nextReqID func() (string, error)
	backoff   func(attempt int) time.Duration
}

func newLaunchHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			IdleConnTimeout:       30 * time.Second,
			ForceAttemptHTTP2:     false,
		},
		Timeout:       14 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// New returns a Client targeting DefaultEndpoint with the reference HTTP
// transport settings (no proxy, HTTP/1.1, redirects disabled, bounded timeouts).
func New(opts ...Option) *Client {
	c := &Client{
		HTTP:     newLaunchHTTPClient(),
		Endpoint: DefaultEndpoint,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// ValidAppID reports whether id matches the WeChat mini-program AppID format
// ("wx" followed by 16 lowercase hexadecimal digits).
func ValidAppID(id string) bool {
	return appIDPattern.MatchString(id)
}

// Sign computes the Ual-Access-Signature header value:
// hex(md5(body + timestamp + salt + key + nonce)).
func Sign(body []byte, timestamp, salt, key, nonce string) string {
	h := md5.New()
	_, _ = h.Write(body)
	_, _ = io.WriteString(h, timestamp)
	_, _ = io.WriteString(h, salt)
	_, _ = io.WriteString(h, key)
	_, _ = io.WriteString(h, nonce)
	return hex.EncodeToString(h.Sum(nil))
}

// BuildConfig hand-encodes a wmpf.LaunchConfig protobuf message and its nested
// field-27 encrypted envelope.
func BuildConfig(appID string, env Envelope) ([]byte, []byte, error) {
	return BuildConfigForHost(appID, hostAppID, env)
}

// BuildConfigForHost builds a launch config whose field-27 host identity is
// supplied by the channel's launch-parameter response (App Store: wxd449...,
// PC Manager: wx5cd60...).
func BuildConfigForHost(appID, channelHostAppID string, env Envelope) ([]byte, []byte, error) {
	if !ValidAppID(appID) || !ValidAppID(channelHostAppID) {
		return nil, nil, errors.New("invalid appid")
	}
	fields := [4]string{env.IV, env.Data, env.Timestamp, env.AuthTag}
	f27Size := len(channelHostAppID) + 2
	for _, v := range fields {
		if v == "" || len(v) > maxEnvelopeFieldBytes {
			return nil, nil, errors.New("invalid launch envelope field")
		}
		f27Size += len(v) + 6
	}
	f27 := make([]byte, 0, f27Size)
	f27 = appendField(f27, 1, []byte(channelHostAppID))
	for i, v := range fields {
		f27 = appendField(f27, uint64(i+2), []byte(v))
	}

	cfg := make([]byte, 0, len(appID)+len(launchConfigExtraJSON)+len(f27)+24)
	cfg = appendField(cfg, 1, []byte(appID))
	cfg = appendField(cfg, 8, []byte(launchConfigExtraJSON))
	cfg = appendField(cfg, 27, f27)
	return cfg, f27, nil
}

// ClassifyApp queries /pc_yyb_client/pcyyb_get_app_detail and classifies the
// app without minting a launch envelope or login buffer. Unlisted apps return
// Listing{Listed: false, State: "unlisted"} with a nil error.
func (c *Client) ClassifyApp(ctx context.Context, session Session, appID string) (Listing, error) {
	out := Listing{AppID: appID, State: "invalid"}
	if !ValidAppID(appID) {
		return out, errors.New("invalid appid")
	}
	detail, err := c.post(ctx, session, pathAppDetail, map[string]any{
		"env_info": map[string]any{"guid": session.GUID, "media_channel": hostScene},
		"pkg_name": appID,
	}, businessMain, "", "")
	if err != nil {
		return out, err
	}
	if object(detail["data"]) == nil || text(detail["code"]) != "0" {
		return out, errors.New("invalid app detail response")
	}
	return classifyDetail(appID, detail), nil
}

// Mint asks the launch service to authorize the requested AppID. A missing
// catalog entry supplies no metadata. An explicit unsupported listing or a
// refusal by either service still stops the launch.
//
// It does not consume a one-time login buffer; call MintBuffer separately when
// a manual login ticket is needed.
func (c *Client) Mint(ctx context.Context, session Session, appID, entry string) (Result, error) {
	if !ValidAppID(appID) || len(entry) > maxEntryBytes {
		return Result{}, errors.New("invalid appid or entry path")
	}
	if !isPCMgrSession(session) && !hasPCSDKScope(session.Scope) {
		return Result{}, errors.New("PCSDK authorization required (missing snsapi_runtime_pcsdk scope)")
	}

	channelHost := hostAppID
	var listing Listing
	listing.State = "listed"
	listing.Detail = map[string]any{}
	refreshed := false
	var env Envelope
	if isPCMgrSession(session) {
		// PC Manager supplies the launch envelope and channel host id through
		// its native command 20158. App Store listing state is not its gate.
		var err error
		env, channelHost, err = c.pcmgrFetchLaunchData(ctx, session, appID, entry)
		if err != nil {
			return Result{}, err
		}
		if detail, derr := c.post(ctx, session, pathAppDetail, map[string]any{
			"env_info": map[string]any{"guid": session.GUID, "media_channel": hostScene},
			"pkg_name": appID,
		}, businessMain, "", ""); derr == nil {
			if info := appInfoFor(detail, appID); info != nil {
				listing.AppName, _ = info["app_name"].(string)
				listing.GameType = integer(info["game_type"])
				listing.Detail = info
			}
		}
	} else {
		var err error
		listing, err = c.ClassifyApp(ctx, session, appID)
		if err != nil {
			return Result{}, err
		}
		if listing.State != "listed" && len(listing.Detail) > 0 {
			if listing.Reason != "" {
				return Result{}, errors.New(listing.Reason)
			}
			return Result{}, errors.New("小程序当前不能直启")
		}
		encryptPayload := map[string]any{
			"app_id":     appID,
			"entry_url":  entry,
			"host_scene": hostScene,
		}
		encrypted, err := c.post(ctx, session, pathEncryptLaunch, encryptPayload, businessMain, encryptAccessKey, encryptAccessSalt)
		if err != nil && isTokenExpired(err) && session.RefreshToken != "" {
			updated, rerr := c.RefreshAccessToken(ctx, session)
			if rerr != nil {
				return Result{}, fmt.Errorf("access token expired (%w); refresh failed: %w", err, rerr)
			}
			session = updated
			refreshed = true
			encrypted, err = c.post(ctx, session, pathEncryptLaunch, encryptPayload, businessMain, encryptAccessKey, encryptAccessSalt)
		}
		if err != nil {
			return Result{}, err
		}
		env, err = parseEnvelope(object(encrypted["encrypt_param"]))
		if err != nil {
			return Result{}, err
		}
	}
	cfg, f27, err := BuildConfigForHost(appID, channelHost, env)
	if err != nil {
		return Result{}, err
	}

	cfgSum := sha256.Sum256(cfg)
	meta := Metadata{
		AppID:        appID,
		AppName:      listing.AppName,
		GameType:     listing.GameType,
		ListingState: listing.State,
		EntryEmpty:   entry == "",
		MintedAt:     c.currentTime().Format("2006-01-02 15:04:05"),
		ConfigBytes:  len(cfg),
		Field27Bytes: len(f27),
		ConfigSHA256: hex.EncodeToString(cfgSum[:]),
	}
	return Result{
		Config:    cfg,
		Field27:   f27,
		Meta:      meta,
		Session:   session,
		Refreshed: refreshed,
	}, nil
}

// MintBuffer returns a validated base64 one-time login buffer. When fresh is
// false and session.LoginBuffer is non-empty, the cached buffer is validated
// and returned without hitting the network. Otherwise it calls
// /pc_yyb_auth/pcyyb_get_wx_login_buffer_auth, refreshing the access token once
// and retrying if the vendor reports an expired token.
func (c *Client) MintBuffer(ctx context.Context, session Session, fresh bool) (BufferResult, error) {
	if !hasPCSDKScope(session.Scope) {
		return BufferResult{}, errors.New("PCSDK authorization required (missing snsapi_runtime_pcsdk scope)")
	}
	ticket := session.LoginBuffer
	refreshed := false
	if fresh || ticket == "" {
		if session.AccessToken == "" {
			return BufferResult{}, errors.New("PCSDK access token is missing")
		}
		buf, err := c.mintBuffer(ctx, session, session.AccessToken)
		if err != nil {
			if isTokenExpired(err) {
				updated, rerr := c.RefreshAccessToken(ctx, session)
				if rerr != nil {
					return BufferResult{}, fmt.Errorf("access token expired (%w); refresh failed: %w", err, rerr)
				}
				session = updated
				refreshed = true
				buf, err = c.mintBuffer(ctx, session, session.AccessToken)
			}
			if err != nil {
				return BufferResult{}, err
			}
		}
		ticket = buf
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(ticket)
	if err != nil || len(decoded) == 0 {
		return BufferResult{}, errors.New("login buffer has invalid base64 encoding")
	}
	sum := sha256.Sum256([]byte(ticket))
	return BufferResult{
		LoginBuffer: ticket,
		LoginSHA256: hex.EncodeToString(sum[:]),
		Session:     session,
		Refreshed:   refreshed,
	}, nil
}

// RefreshAccessToken renews an expired access token via the signed
// /pc_yyb/pcyyb_refresh_token endpoint and returns a copy of session with the
// rotated access token, refresh token, and Cookie header applied.
func (c *Client) RefreshAccessToken(ctx context.Context, session Session) (Session, error) {
	if session.RefreshToken == "" {
		return Session{}, errors.New("PCSDK refresh token is missing")
	}
	payload := map[string]any{
		"userInfo": map[string]any{
			"openId":       session.OpenID,
			"refreshToken": session.RefreshToken,
			"accessToken":  session.AccessToken,
			"loginType":    session.LoginType,
		},
	}
	raw, err := encodeJSON(payload)
	if err != nil {
		return Session{}, errors.New("failed to encode refresh request")
	}
	ts, nonce, reqID, err := c.requestTokens()
	if err != nil {
		return Session{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint()+pathRefreshToken, bytes.NewReader(raw))
	if err != nil {
		return Session{}, fmt.Errorf("invalid refresh endpoint: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", yybUserAgent)
	req.Header.Set("Origin", yybOrigin)
	req.Header.Set("Referer", yybReferer)
	req.Header.Set("Ual-Access-Businessid", businessMain)
	req.Header.Set("Ual-Access-Timestamp", ts)
	req.Header.Set("Ual-Access-Nonce", nonce)
	req.Header.Set("Ual-Access-Signature", Sign(raw, ts, encryptAccessSalt, encryptAccessKey, nonce))
	req.Header.Set("Ual-Access-Requestid", reqID)
	if session.GUID != "" {
		req.Header.Set("Ual-Access-Guid", session.GUID)
	}
	if session.OpenID != "" {
		req.Header.Set("Ual-Access-Openid", session.OpenID)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return Session{}, fmt.Errorf("access token refresh request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Session{}, fmt.Errorf("access token refresh HTTP %d", resp.StatusCode)
	}
	newToken := ""
	for _, ck := range resp.Cookies() {
		if strings.EqualFold(ck.Name, "accesstoken") && ck.Value != "" {
			newToken = ck.Value
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRefreshRespBytes+1))
	if err != nil || len(data) > maxRefreshRespBytes {
		return Session{}, errors.New("access token refresh response unreadable or too large")
	}
	var answer struct {
		Ret      int    `json:"ret"`
		Code     int    `json:"code"`
		Msg      string `json:"msg"`
		Message  string `json:"message"`
		UserInfo struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			OpenID       string `json:"openid"`
		} `json:"user_info"`
	}
	if json.Unmarshal(data, &answer) != nil {
		return Session{}, fmt.Errorf("access token refresh returned invalid JSON (HTTP %d)", resp.StatusCode)
	}
	if answer.Ret != 0 || answer.Code != 0 {
		msg := answer.Msg
		if msg == "" {
			msg = answer.Message
		}
		return Session{}, &VendorError{
			Path:    pathRefreshToken,
			Ret:     answer.Ret,
			Code:    strconv.Itoa(answer.Code),
			Message: msg,
		}
	}
	if answer.UserInfo.AccessToken != "" {
		newToken = answer.UserInfo.AccessToken
	}
	if newToken == "" {
		cookieNames := make([]string, 0, len(resp.Cookies()))
		for _, ck := range resp.Cookies() {
			cookieNames = append(cookieNames, ck.Name)
		}
		return Session{}, fmt.Errorf("access token refresh returned no new token (ret=%d, code=%d, cookies=%v)", answer.Ret, answer.Code, cookieNames)
	}
	nextRefresh := answer.UserInfo.RefreshToken
	if nextRefresh == "" {
		nextRefresh = session.RefreshToken
	}

	updated := session
	updated.AccessToken = newToken
	updated.RefreshToken = nextRefresh
	updated.Cookie = replaceCookieValue(updated.Cookie, "accesstoken", newToken)
	updated.Cookie = replaceCookieValue(updated.Cookie, "refreshtoken", nextRefresh)
	return updated, nil
}

func (c *Client) mintBuffer(ctx context.Context, session Session, accessToken string) (string, error) {
	// The buffer endpoint's user_id is the device key, not Ual-Access-Guid.
	deviceKey := session.DeviceKey
	if deviceKey == "" {
		deviceKey = defaultDeviceKey
	}
	payload := map[string]any{
		"extInfo": map[string]any{
			"listS": map[string]any{
				"unionid":      map[string]any{"value": []any{nil}},
				"user_id":      map[string]any{"value": []string{deviceKey}},
				"access_token": map[string]any{"value": []string{accessToken}},
			},
			"listI": map[string]any{
				"user_type": map[string]any{"value": []int{1}},
			},
		},
	}
	res, err := c.post(ctx, session, pathLoginBuffer, payload, businessAuth, authAccessKey, "")
	if err != nil {
		return "", err
	}
	values, _ := object(object(object(res["ext_info"])["list_s"])["login_buffer"])["value"].([]any)
	if len(values) == 0 {
		return "", errors.New("login buffer response missing value")
	}
	ticket := text(values[0])
	if ticket == "" {
		return "", errors.New("login buffer response is empty")
	}
	return ticket, nil
}

func (c *Client) post(ctx context.Context, session Session, path string, value any, business, key, salt string) (map[string]any, error) {
	raw, err := encodeJSON(value)
	if err != nil {
		return nil, errors.New("failed to encode launch request body")
	}

	// Retry transport errors and 5xx with a fresh nonce, timestamp, request ID,
	// and closed connection; transient EOFs/timeouts on stale keep-alive sockets
	// are common on these endpoints. Business errors (4xx / non-zero code) are
	// returned immediately without retry.
	var res *http.Response
	for attempt := range maxPostAttempts {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint()+path, bytes.NewReader(raw))
		if rerr != nil {
			return nil, errors.New("invalid launch endpoint URL")
		}
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
		if attempt > 0 {
			req.Close = true
		}
		ts, nonce, reqID, terr := c.requestTokens()
		if terr != nil {
			return nil, terr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", session.Cookie)
		req.Header.Set("User-Agent", yybUserAgent)
		req.Header.Set("Origin", yybOrigin)
		req.Header.Set("Referer", yybReferer)
		req.Header.Set("Ual-Access-Guid", session.GUID)
		req.Header.Set("Ual-Access-Openid", session.OpenID)
		req.Header.Set("Ual-Access-Businessid", business)
		req.Header.Set("Ual-Access-Timestamp", ts)
		req.Header.Set("Ual-Access-Nonce", nonce)
		req.Header.Set("Ual-Access-Requestid", reqID)
		if key != "" {
			req.Header.Set("Ual-Access-Signature", Sign(raw, ts, salt, key, nonce))
		}

		res, err = c.httpClient().Do(req)
		if err == nil && res.StatusCode < 500 {
			break
		}
		statusCode := 0
		if res != nil {
			statusCode = res.StatusCode
			res.Body.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt == maxPostAttempts-1 {
			if err != nil {
				return nil, fmt.Errorf("launch service request failed (after %d attempts): %w", maxPostAttempts, err)
			}
			return nil, fmt.Errorf("launch service HTTP %d (after %d attempts)", statusCode, maxPostAttempts)
		}
		wait := c.retryBackoff(attempt)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("launch service HTTP %d", res.StatusCode)
	}
	rawResponse, err := io.ReadAll(io.LimitReader(res.Body, maxPostResponseBytes+1))
	if err != nil || len(rawResponse) > maxPostResponseBytes {
		return nil, errors.New("launch service response unreadable or too large")
	}
	var response map[string]any
	if json.Unmarshal(rawResponse, &response) != nil || response == nil {
		return nil, errors.New("launch service returned invalid JSON")
	}
	if code, ok := response["code"]; ok {
		codeStr := text(code)
		if integer(code) != 0 || codeStr != "0" {
			msg := text(response["msg"])
			if msg == "" {
				msg = text(response["message"])
			}
			return nil, &VendorError{
				Path:    path,
				Code:    codeStr,
				Message: msg,
			}
		}
	}
	return response, nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTPClient
}

func (c *Client) endpoint() string {
	if c.Endpoint != "" {
		return strings.TrimRight(c.Endpoint, "/")
	}
	return DefaultEndpoint
}

var pcmgrPublicKeyBase64 = "MIGJAoGBAL6yyUhfCwUl37nvZ1Y3wqLxdIeuM1HegcWfoyWW9TJ3PF/Y8VSgdyuJjsN14F608TG5SlGagfT+i3j7JMqKI/Bq6F+nMISkgvMtrQ5NDsbGwerhop1R3MRxIjkNW4ZBtkElF3QbR41K1vpXRtl1goTbL1YTEm75EHNlFoDBIverAgMBAAE="

func (c *Client) pcmgrEndpoint() string {
	if c.PcmgrEndpoint != "" {
		return strings.TrimRight(c.PcmgrEndpoint, "/") + "/"
	}
	return pcmgrNativeURL
}

func isPCMgrSession(session Session) bool {
	return strings.EqualFold(strings.TrimSpace(session.Provider), "pcmgr") && session.LoginKey != ""
}

func pcmgrSessionCreds(session Session) ([]byte, string, error) {
	guidText := strings.ToLower(strings.TrimSpace(session.ClientGUID))
	guid, err := hex.DecodeString(guidText)
	if err != nil || len(guid) != 16 {
		return nil, "", errors.New("PC Manager credentials missing client_guid")
	}
	if session.AccountID == 0 || strings.TrimSpace(session.LoginKey) == "" {
		return nil, "", errors.New("PC Manager credentials missing account_id or loginkey")
	}
	return guid, guidText, nil
}

func pcmgrPBField(num uint64, value []byte) []byte {
	return appendField(nil, num, value)
}

func pcmgrPBVarint(num, value uint64) []byte {
	out := binary.AppendUvarint(nil, num<<3|0)
	return binary.AppendUvarint(out, value)
}

// pcmgrFetchLaunchData mints the PC Manager mini-program launch envelope via
// native command 20158. The response carries the channel host appid and the
// four encrypted launch parameter fields.
func (c *Client) pcmgrFetchLaunchData(ctx context.Context, session Session, appID, entry string) (Envelope, string, error) {
	guid, _, err := pcmgrSessionCreds(session)
	if err != nil {
		return Envelope{}, "", err
	}
	request := append(pcmgrPBField(1, []byte(appID)), pcmgrPBField(2, []byte(entry))...)
	raw, err := c.pcmgrCallNative(ctx, pcmgrCmdLaunchData, guid, request)
	if err != nil {
		return Envelope{}, "", err
	}
	message, err := parsePCMgrPBMessage(raw)
	if err != nil {
		return Envelope{}, "", err
	}
	if code, ok := message.ints[1]; ok && code != 0 {
		msg := message.text(2)
		if msg == "" {
			msg = fmt.Sprintf("code %d", code)
		}
		return Envelope{}, "", fmt.Errorf("PC Manager launch data rejected: %s", msg)
	}
	channelHost := message.text(3)
	if !ValidAppID(channelHost) {
		return Envelope{}, "", errors.New("PC Manager launch data missing host appid")
	}
	env := Envelope{IV: message.text(4), Data: message.text(5), Timestamp: message.text(6), AuthTag: message.text(7)}
	if env.IV == "" || env.Data == "" || env.Timestamp == "" || env.AuthTag == "" {
		return Envelope{}, "", errors.New("PC Manager launch data incomplete")
	}
	return env, channelHost, nil
}

func pcmgrPutBlob(out []byte, tag byte, value []byte) []byte {
	out = append(out, tag, 14, 1)
	out = binary.BigEndian.AppendUint32(out, uint32(len(value)))
	return append(out, value...)
}

func pcmgrMakePacketHeader(cmd uint16, seq uint32, size int) []byte {
	header := make([]byte, pcmgrPacketHeader)
	binary.BigEndian.PutUint16(header[0:2], 11)
	binary.BigEndian.PutUint16(header[2:4], cmd)
	binary.BigEndian.PutUint16(header[4:6], pcmgrPacketHeader)
	binary.BigEndian.PutUint16(header[6:8], 0x5200)
	binary.BigEndian.PutUint32(header[8:12], uint32(size))
	binary.BigEndian.PutUint32(header[12:16], seq)
	binary.BigEndian.PutUint16(header[40:42], 1)
	return header
}

func pcmgrParseKV(raw []byte) (map[string][]byte, error) {
	if len(raw) < 4 {
		return nil, errors.New("PC Manager bootstrap truncated")
	}
	count := binary.BigEndian.Uint32(raw[0:4])
	if count > 64 {
		return nil, errors.New("PC Manager bootstrap too large")
	}
	at := 4
	widths := []int{0, 1, 1, 2, 2, 4, 4, 8, 8, 4, 8, 16, 20, -1, -1, -1, -1, 4, -1, 0}
	values := map[string][]byte{}
	for i := uint32(0); i < count; i++ {
		if at+2 > len(raw) {
			return nil, errors.New("PC Manager bootstrap key truncated")
		}
		size := int(binary.BigEndian.Uint16(raw[at : at+2]))
		at += 2
		if size < 1 || size > 128 || at+size+2 > len(raw) {
			return nil, errors.New("PC Manager bootstrap key invalid")
		}
		name := strings.TrimRight(string(raw[at:at+size]), "\x00")
		at += size
		kind := raw[at]
		at += 2
		if int(kind) >= len(widths) {
			return nil, errors.New("PC Manager bootstrap type invalid")
		}
		length := widths[kind]
		if length <= 0 {
			if at+4 > len(raw) {
				return nil, errors.New("PC Manager bootstrap length truncated")
			}
			length = int(binary.BigEndian.Uint32(raw[at : at+4]))
			at += 4
		}
		if length < 0 || at+length > len(raw) {
			return nil, errors.New("PC Manager bootstrap value truncated")
		}
		if _, exists := values[name]; exists {
			return nil, errors.New("PC Manager bootstrap duplicate key")
		}
		values[name] = append([]byte(nil), raw[at:at+length]...)
		at += length
	}
	if at != len(raw) {
		return nil, errors.New("PC Manager bootstrap trailing data")
	}
	return values, nil
}

func pcmgrNonce(iv []byte, seq uint32, response bool) []byte {
	nonce := append([]byte(nil), iv...)
	offset := 0
	if response {
		offset = 4
	}
	current := binary.LittleEndian.Uint32(nonce[offset : offset+4])
	binary.LittleEndian.PutUint32(nonce[offset:offset+4], current+seq)
	return nonce
}

func pcmgrGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("PC Manager session key invalid")
	}
	return cipher.NewGCM(block)
}

func pcmgrOpenPacket(raw, key, iv []byte, cmd uint16, seq uint32) ([]byte, error) {
	if len(raw) < pcmgrPacketHeader || len(raw) > 2_000_000 {
		return nil, errors.New("PC Manager response packet invalid")
	}
	if binary.BigEndian.Uint16(raw[0:2]) != 11 || binary.BigEndian.Uint16(raw[2:4]) != cmd ||
		binary.BigEndian.Uint16(raw[4:6]) != pcmgrPacketHeader ||
		int(binary.BigEndian.Uint32(raw[8:12])) != len(raw) ||
		binary.BigEndian.Uint32(raw[12:16]) != seq {
		return nil, errors.New("PC Manager response header mismatch")
	}
	ciphertext := append([]byte(nil), raw[pcmgrPacketHeader:]...)
	ciphertext = append(ciphertext, raw[24:40]...)
	gcm, err := pcmgrGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, pcmgrNonce(iv, seq, true), ciphertext, nil)
	if err != nil {
		return nil, errors.New("PC Manager response decrypt failed")
	}
	if len(plain) < pcmgrInnerHeader || binary.BigEndian.Uint16(plain[0:2]) != 11 ||
		binary.BigEndian.Uint16(plain[2:4]) != cmd || binary.BigEndian.Uint32(plain[4:8]) != seq {
		return nil, errors.New("PC Manager response inner header mismatch")
	}
	return plain[pcmgrInnerHeader:], nil
}

func pcmgrPost(ctx context.Context, hc *http.Client, endpoint string, packet []byte) ([]byte, error) {
	// Retry transport-level failures only. The bootstrap (395) and business
	// commands (20138/20158) each POST to conna.gj.qq.com over keep-alive
	// HTTP/1.1; a stale idle socket closed by the server returns io.EOF to a
	// non-replayable POST without net/http retrying it, so one transient
	// connection close would otherwise fail the whole launch.
	const attempts = 3
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(packet))
		if err != nil {
			return nil, errors.New("PC Manager endpoint invalid")
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		if attempt > 0 {
			req.Close = true
		}
		resp, err := hc.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, fmt.Errorf("PC Manager request failed: %w", ctx.Err())
			}
			if attempt == attempts-1 {
				break
			}
			wait := defaultBackoffs[min(attempt, len(defaultBackoffs)-1)]
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, fmt.Errorf("PC Manager request failed: %w", ctx.Err())
			case <-timer.C:
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, fmt.Errorf("PC Manager HTTP %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 2_000_001))
		resp.Body.Close()
		if err != nil || len(raw) > 2_000_000 {
			return nil, errors.New("PC Manager response unreadable or too large")
		}
		return raw, nil
	}
	return nil, fmt.Errorf("PC Manager request failed: %w", lastErr)
}

func (c *Client) pcmgrCallNative(ctx context.Context, cmd uint16, guid, request []byte) ([]byte, error) {
	if len(guid) != 16 || len(request) > 1_000_000 {
		return nil, errors.New("PC Manager request invalid")
	}
	var seed [48]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return nil, errors.New("PC Manager random generation failed")
	}
	key, iv := seed[:16], seed[16:28]
	seq := binary.LittleEndian.Uint32(seed[28:32]) & 0x7ffffffe
	var auth []byte
	auth = binary.BigEndian.AppendUint32(auth, 5)
	auth = pcmgrPutBlob(auth, 1, key)
	auth = pcmgrPutBlob(auth, 2, iv)
	auth = append(auth, 3, 6, 1)
	auth = binary.LittleEndian.AppendUint32(auth, seq)
	auth = append(auth, 4, 8, 1)
	auth = append(auth, make([]byte, 8)...)
	auth = pcmgrPutBlob(auth, 5, guid)
	der, err := base64.StdEncoding.DecodeString(pcmgrPublicKeyBase64)
	if err != nil {
		return nil, errors.New("PC Manager public key invalid")
	}
	pub, err := x509.ParsePKCS1PublicKey(der)
	if err != nil {
		return nil, errors.New("PC Manager public key invalid")
	}
	sealed, err := rsa.EncryptPKCS1v15(rand.Reader, pub, auth)
	if err != nil {
		return nil, errors.New("PC Manager bootstrap encryption failed")
	}
	packet := append(pcmgrMakePacketHeader(pcmgrCmdBootstrap, seq, pcmgrPacketHeader+len(sealed)), sealed...)
	raw, err := pcmgrPost(ctx, c.httpClient(), c.pcmgrEndpoint(), packet)
	if err != nil {
		return nil, err
	}
	plain, err := pcmgrOpenPacket(raw, key, iv, pcmgrCmdBootstrap, seq)
	if err != nil {
		return nil, err
	}
	bootstrap, err := pcmgrParseKV(plain)
	if err != nil {
		return nil, err
	}
	if ret := bootstrap["ret"]; len(ret) != 4 || binary.LittleEndian.Uint32(ret) != 0 {
		return nil, errors.New("PC Manager bootstrap rejected")
	}
	sessionKey, sessionIV, sessionID := bootstrap["session_key"], bootstrap["session_aes_iv"], bootstrap["session_id"]
	if len(sessionKey) != 16 || len(sessionIV) != 12 || len(sessionID) != 8 {
		return nil, errors.New("PC Manager bootstrap missing session")
	}
	seq++
	head := pcmgrPBField(1, guid)
	head = append(head, pcmgrPBField(2, nil)...)
	head = append(head, pcmgrPBField(3, []byte(pcmgrService))...)
	body := pcmgrPBVarint(1, uint64(seq))
	body = append(body, pcmgrPBVarint(2, uint64(cmd))...)
	body = append(body, pcmgrPBField(3, head)...)
	body = append(body, pcmgrPBField(4, request)...)
	inner := make([]byte, pcmgrInnerHeader)
	binary.BigEndian.PutUint16(inner[0:2], 11)
	binary.BigEndian.PutUint16(inner[2:4], cmd)
	binary.BigEndian.PutUint32(inner[4:8], seq)
	binary.BigEndian.PutUint32(inner[8:12], uint32(pcmgrInnerHeader+len(body)))
	binary.BigEndian.PutUint32(inner[12:16], 2010)
	binary.BigEndian.PutUint32(inner[36:40], seq)
	binary.BigEndian.PutUint32(inner[40:44], pcmgrProductVersion)
	binary.BigEndian.PutUint16(inner[60:62], 1)
	gcm, err := pcmgrGCM(sessionKey)
	if err != nil {
		return nil, err
	}
	sealedBody := gcm.Seal(nil, pcmgrNonce(sessionIV, seq, false), append(inner, body...), nil)
	outer := pcmgrMakePacketHeader(cmd, seq, pcmgrPacketHeader+len(sealedBody)-16)
	copy(outer[16:24], sessionID)
	copy(outer[24:40], sealedBody[len(sealedBody)-16:])
	outer = append(outer, sealedBody[:len(sealedBody)-16]...)
	raw, err = pcmgrPost(ctx, c.httpClient(), c.pcmgrEndpoint(), outer)
	if err != nil {
		return nil, err
	}
	plain, err = pcmgrOpenPacket(raw, sessionKey, sessionIV, cmd, seq)
	if err != nil {
		return nil, err
	}
	envelope, err := parsePCMgrPBMessage(plain)
	if err != nil {
		return nil, err
	}
	if value, ok := envelope.ints[2]; !ok || value != uint64(cmd) {
		return nil, errors.New("PC Manager response command mismatch")
	}
	responseBlob, ok := envelope.blobs[3]
	if !ok {
		return nil, errors.New("PC Manager response missing body")
	}
	response, err := parsePCMgrPBMessage(responseBlob)
	if err != nil {
		return nil, err
	}
	if value, ok := response.ints[1]; !ok || value != uint64(seq) {
		return nil, errors.New("PC Manager response sequence mismatch")
	}
	for _, n := range []uint32{2, 3} {
		if value, ok := response.ints[n]; ok && value != 0 {
			return nil, fmt.Errorf("PC Manager command %d rejected (code %d)", cmd, value)
		}
	}
	data, ok := response.blobs[4]
	if !ok || len(data) == 0 {
		return nil, errors.New("PC Manager response missing data")
	}
	return data, nil
}

type pcmgrPBMessage struct {
	ints  map[uint32]uint64
	blobs map[uint32][]byte
}

func parsePCMgrPBMessage(raw []byte) (*pcmgrPBMessage, error) {
	m := &pcmgrPBMessage{ints: map[uint32]uint64{}, blobs: map[uint32][]byte{}}
	at := 0
	for at < len(raw) {
		key, n := binary.Uvarint(raw[at:])
		if n <= 0 {
			return nil, errors.New("PC Manager message field invalid")
		}
		at += n
		fieldNum := uint32(key >> 3)
		wire := byte(key & 7)
		if fieldNum == 0 {
			return nil, errors.New("PC Manager message field zero")
		}
		switch wire {
		case 0:
			value, n2 := binary.Uvarint(raw[at:])
			if n2 <= 0 {
				return nil, errors.New("PC Manager message truncated")
			}
			at += n2
			if _, exists := m.ints[fieldNum]; exists {
				return nil, errors.New("PC Manager message duplicate field")
			}
			m.ints[fieldNum] = value
		case 2:
			length, n2 := binary.Uvarint(raw[at:])
			if n2 <= 0 || length > uint64(len(raw)-at-n2) {
				return nil, errors.New("PC Manager message truncated")
			}
			at += n2
			if _, exists := m.blobs[fieldNum]; exists {
				return nil, errors.New("PC Manager message duplicate field")
			}
			m.blobs[fieldNum] = append([]byte(nil), raw[at:at+int(length)]...)
			at += int(length)
		default:
			return nil, errors.New("PC Manager message unsupported wire type")
		}
	}
	return m, nil
}

func (m *pcmgrPBMessage) text(field uint32) string {
	if v, ok := m.blobs[field]; ok {
		return string(v)
	}
	return ""
}

func (c *Client) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) retryBackoff(attempt int) time.Duration {
	if c.backoff != nil {
		return c.backoff(attempt)
	}
	return defaultBackoffs[min(attempt, len(defaultBackoffs)-1)]
}

func (c *Client) requestTokens() (ts, nonce, reqID string, err error) {
	ts = strconv.FormatInt(c.currentTime().UnixMilli(), 10)
	if c.nextNonce != nil {
		nonce, err = c.nextNonce()
	} else {
		n, nerr := rand.Int(rand.Reader, big.NewInt(10000))
		if nerr != nil {
			return "", "", "", errors.New("failed to generate request nonce")
		}
		nonce = n.String()
	}
	if err != nil {
		return "", "", "", err
	}
	if c.nextReqID != nil {
		reqID, err = c.nextReqID()
	} else {
		var buf [8]byte
		if _, rerr := rand.Read(buf[:]); rerr != nil {
			return "", "", "", errors.New("failed to generate request id")
		}
		reqID = hex.EncodeToString(buf[:])
	}
	if err != nil {
		return "", "", "", err
	}
	return ts, nonce, reqID, nil
}

func appInfoFor(detail map[string]any, appID string) map[string]any {
	apps := object(object(detail["data"])["apps"])
	for _, v := range apps {
		if candidate := object(v); candidate["pkg_name"] == appID {
			return candidate
		}
	}
	return nil
}

func classifyDetail(appID string, detail map[string]any) Listing {
	out := Listing{AppID: appID, State: "unlisted"}
	apps := object(object(detail["data"])["apps"])
	if len(apps) == 0 {
		out.Reason = "app detail returned no apps"
		return out
	}
	info := appInfoFor(detail, appID)
	if info == nil {
		out.Reason = "app detail did not contain target app"
		return out
	}
	out.Detail = info
	out.AppName, _ = info["app_name"].(string)
	out.GameType = integer(info["game_type"])
	out.Status = integer(info["status"])
	if out.Status == 1 && (out.GameType == 2 || out.GameType == 3) {
		out.Listed = true
		out.State = "listed"
	} else {
		out.State = "unlisted"
		out.Reason = fmt.Sprintf("status=%d game_type=%d is not supported for direct launch; two-hop is allowed", out.Status, out.GameType)
	}
	return out
}

func parseEnvelope(m map[string]any) (Envelope, error) {
	if m == nil {
		return Envelope{}, errors.New("invalid launch envelope field")
	}
	var vals [4]string
	for i, key := range []string{"iv", "data", "timestamp", "authtag"} {
		v, ok := m[key].(string)
		if !ok || v == "" || len(v) > maxEnvelopeFieldBytes {
			return Envelope{}, errors.New("invalid launch envelope field")
		}
		vals[i] = v
	}
	return Envelope{
		IV:        vals[0],
		Data:      vals[1],
		Timestamp: vals[2],
		AuthTag:   vals[3],
	}, nil
}

func encodeJSON(value any) ([]byte, error) {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	// Disable HTML escaping so '&' in entry URLs is not rewritten to \u0026
	// before computing Ual-Access-Signature.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(body.Bytes(), []byte{'\n'}), nil
}

func appendField(dst []byte, num uint64, value []byte) []byte {
	dst = binary.AppendUvarint(dst, num<<3|2)
	dst = binary.AppendUvarint(dst, uint64(len(value)))
	return append(dst, value...)
}

func hasPCSDKScope(scope string) bool {
	s := strings.ReplaceAll(scope, "%2C", ",")
	s = strings.ReplaceAll(s, "%2c", ",")
	for _, part := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	}) {
		if part == requiredPCSDKScope {
			return true
		}
	}
	return false
}

func isTokenExpired(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "access_token expired") ||
		strings.Contains(msg, "42001") ||
		strings.Contains(msg, "40001") ||
		strings.Contains(msg, "invalid credential") ||
		strings.Contains(msg, "not latest")
}

func replaceCookieValue(cookie, name, value string) string {
	if cookie == "" {
		return ""
	}
	rawParts := strings.Split(cookie, ";")
	out := make([]string, 0, len(rawParts))
	replaced := false
	for _, part := range rawParts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		if !replaced {
			k, _, ok := strings.Cut(trimmed, "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), name) {
				out = append(out, strings.TrimSpace(k)+"="+url.PathEscape(value))
				replaced = true
				continue
			}
		}
		out = append(out, trimmed)
	}
	return strings.Join(out, "; ")
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func text(v any) string {
	if v == nil {
		return ""
	}
	switch n := v.(type) {
	case string:
		return n
	case json.Number:
		return n.String()
	case float64:
		if n == float64(int64(n)) && n >= -1e15 && n <= 1e15 {
			return strconv.FormatInt(int64(n), 10)
		}
		return strconv.FormatFloat(n, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

func integer(v any) int {
	n, _ := strconv.Atoi(text(v))
	return n
}
