package launch

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testAppID = "wx0123456789abcdef"

func newTestClient(endpoint string) *Client {
	c := New(WithEndpoint(endpoint))
	c.backoff = func(int) time.Duration { return 0 }
	return c
}

func TestBuildConfigMatchesReferenceBytes(t *testing.T) {
	cfg, f27, err := BuildConfig(testAppID, Envelope{
		IV:        "IV",
		Data:      "DATA",
		Timestamp: "123",
		AuthTag:   "TAG",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Frozen bytes from WMPFWorkbench-go native/internal/launch/inputs_test.go.
	want, err := hex.DecodeString("0a12777830313233343536373839616263646566421c7b22726571756972655f68776e645f6e6f74696679223a747275657dda01280a12777864343439373733323862333665363437120249561a044441544122033132332a03544147")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cfg, want) || len(f27) != 40 {
		t.Fatalf("cfg=%x (want %x), len(f27)=%d (want 40)", cfg, want, len(f27))
	}
}

func TestBuildConfigValidation(t *testing.T) {
	validEnv := Envelope{IV: "IV", Data: "DATA", Timestamp: "123", AuthTag: "TAG"}
	for _, badID := range []string{"", "wx1234", "WX0123456789abcdef", "wx0123456789abcdeg", "ab0123456789abcdef"} {
		if _, _, err := BuildConfig(badID, validEnv); err == nil {
			t.Errorf("BuildConfig(%q) succeeded, want error", badID)
		}
	}
	badEnvs := []Envelope{
		{Data: "DATA", Timestamp: "123", AuthTag: "TAG"},
		{IV: "IV", Timestamp: "123", AuthTag: "TAG"},
		{IV: "IV", Data: "DATA", AuthTag: "TAG"},
		{IV: "IV", Data: "DATA", Timestamp: "123"},
		{IV: strings.Repeat("a", maxEnvelopeFieldBytes+1), Data: "DATA", Timestamp: "123", AuthTag: "TAG"},
	}
	for i, env := range badEnvs {
		if _, _, err := BuildConfig(testAppID, env); err == nil {
			t.Errorf("badEnvs[%d] succeeded, want error", i)
		}
	}
}

func TestSignAndRequestSignatureHeader(t *testing.T) {
	const (
		fixedTS    = int64(1700000000123)
		fixedTSStr = "1700000000123"
		fixedNonce = "4242"
		fixedReqID = "0102030405060708"
		fixedKey   = "test-signing-key"
		fixedSalt  = "test-salt"
	)

	// Verify Sign directly against independent MD5 calculation.
	fixedBody := []byte(`{"app_id":"wx0123456789abcdef","entry_url":"?q=中文&x=1"}`)
	sum := md5.Sum([]byte(string(fixedBody) + fixedTSStr + fixedSalt + fixedKey + fixedNonce))
	wantSig := hex.EncodeToString(sum[:])
	if got := Sign(fixedBody, fixedTSStr, fixedSalt, fixedKey, fixedNonce); got != wantSig {
		t.Fatalf("Sign() = %q, want %q", got, wantSig)
	}

	var (
		gotBody   []byte
		gotHeader http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotHeader = r.Header.Clone()
		_, _ = io.WriteString(w, `{"code":0}`)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	c.now = func() time.Time { return time.UnixMilli(fixedTS) }
	c.nextNonce = func() (string, error) { return fixedNonce, nil }
	c.nextReqID = func() (string, error) { return fixedReqID, nil }

	sess := Session{Cookie: "fixture=1", GUID: "guid-1", OpenID: "oid-1"}
	payload := map[string]any{"app_id": testAppID, "entry_url": "?q=中文&x=1"}
	if _, err := c.post(context.Background(), sess, "/test/sign", payload, "pc_yyb", fixedKey, fixedSalt); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(gotBody), `\u0026`) {
		t.Fatalf("body had HTML-escaped ampersand: %s", gotBody)
	}
	if !bytes.Equal(gotBody, fixedBody) {
		t.Fatalf("body = %s, want %s", gotBody, fixedBody)
	}
	if got := gotHeader.Get("Ual-Access-Signature"); got != wantSig {
		t.Fatalf("Ual-Access-Signature = %q, want %q", got, wantSig)
	}
	if got := gotHeader.Get("Ual-Access-Timestamp"); got != fixedTSStr {
		t.Fatalf("Ual-Access-Timestamp = %q, want %q", got, fixedTSStr)
	}
	if got := gotHeader.Get("Ual-Access-Nonce"); got != fixedNonce {
		t.Fatalf("Ual-Access-Nonce = %q, want %q", got, fixedNonce)
	}
	if got := gotHeader.Get("Ual-Access-Requestid"); got != fixedReqID {
		t.Fatalf("Ual-Access-Requestid = %q, want %q", got, fixedReqID)
	}
	if got := gotHeader.Get("Ual-Access-Businessid"); got != "pc_yyb" {
		t.Fatalf("Ual-Access-Businessid = %q, want pc_yyb", got)
	}
	if got := gotHeader.Get("Ual-Access-Guid"); got != "guid-1" {
		t.Fatalf("Ual-Access-Guid = %q, want guid-1", got)
	}
	if got := gotHeader.Get("Ual-Access-Openid"); got != "oid-1" {
		t.Fatalf("Ual-Access-Openid = %q, want oid-1", got)
	}
	if got := gotHeader.Get("Cookie"); got != "fixture=1" {
		t.Fatalf("Cookie = %q, want fixture=1", got)
	}
	if got := gotHeader.Get("Origin"); got != yybOrigin {
		t.Fatalf("Origin = %q, want %q", got, yybOrigin)
	}
	if got := gotHeader.Get("Referer"); got != yybReferer {
		t.Fatalf("Referer = %q, want %q", got, yybReferer)
	}
	if got := gotHeader.Get("User-Agent"); got != yybUserAgent {
		t.Fatalf("User-Agent = %q, want %q", got, yybUserAgent)
	}
}

func TestPostRetriesTransportFailure(t *testing.T) {
	var calls atomic.Int32
	var nonces []string
	var sawCloseOnRetry bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		nonces = append(nonces, r.Header.Get("Ual-Access-Nonce"))
		if n == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("ResponseWriter does not implement http.Hijacker")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatalf("hijack: %v", err)
			}
			conn.Close()
			return
		}
		if r.Close {
			sawCloseOnRetry = true
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "pkg_name") {
			t.Errorf("retry lost request body: %s", body)
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"apps":{}}}`)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	var nonceSeq atomic.Int32
	c.nextNonce = func() (string, error) {
		return string(rune('1' + nonceSeq.Add(1))), nil
	}
	res, err := c.post(context.Background(), Session{GUID: "g"}, pathAppDetail, map[string]any{"pkg_name": testAppID}, businessMain, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || calls.Load() != 2 {
		t.Fatalf("calls=%d res=%v, want 2 attempts and non-nil result", calls.Load(), res)
	}
	if !sawCloseOnRetry {
		t.Error("expected Connection: close on retry attempt")
	}
	if len(nonces) != 2 || nonces[0] == nonces[1] {
		t.Errorf("expected fresh nonce on retry, got %v", nonces)
	}
}

func TestPostRetriesHTTP5xx(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"ok":true}`)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	res, err := c.post(context.Background(), Session{GUID: "g"}, pathAppDetail, map[string]any{"pkg_name": testAppID}, businessMain, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 || res["ok"] != true {
		t.Fatalf("calls=%d res=%v, want 3 attempts", calls.Load(), res)
	}

	// Exhausting all 4 attempts on persistent 5xx must fail cleanly.
	var failCalls atomic.Int32
	srvFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		failCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srvFail.Close()

	cFail := newTestClient(srvFail.URL)
	_, err = cFail.post(context.Background(), Session{GUID: "g"}, pathAppDetail, map[string]any{"pkg_name": testAppID}, businessMain, "", "")
	if err == nil {
		t.Fatal("expected error after exhausting 5xx retries")
	}
	if failCalls.Load() != maxPostAttempts {
		t.Fatalf("calls=%d, want %d", failCalls.Load(), maxPostAttempts)
	}
	if !strings.Contains(err.Error(), "502") {
		t.Fatalf("error %q should mention HTTP 502", err)
	}
}

func TestPostDoesNotRetryBusinessOr4xxError(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantCode string
		wantMsg  string
		wantVE   bool
	}{
		{
			name:     "numeric_code_with_msg",
			status:   http.StatusOK,
			body:     `{"code":100401,"msg":"session expired or invalid cookie"}`,
			wantCode: "100401",
			wantMsg:  "session expired or invalid cookie",
			wantVE:   true,
		},
		{
			name:     "large_numeric_code_no_scientific_notation",
			status:   http.StatusOK,
			body:     `{"code":1000001,"message":"ticket rejected"}`,
			wantCode: "1000001",
			wantMsg:  "ticket rejected",
			wantVE:   true,
		},
		{
			name:   "http_403_not_retried",
			status: http.StatusForbidden,
			body:   `forbidden`,
			wantVE: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			c := newTestClient(srv.URL)
			_, err := c.post(context.Background(), Session{GUID: "g"}, pathEncryptLaunch, map[string]any{"app_id": testAppID}, businessMain, encryptAccessKey, encryptAccessSalt)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if calls.Load() != 1 {
				t.Fatalf("calls=%d, want exactly 1 (must not retry)", calls.Load())
			}
			if tc.wantVE {
				var ve *VendorError
				if !errors.As(err, &ve) {
					t.Fatalf("error %T (%v) is not *VendorError", err, err)
				}
				if ve.Code != tc.wantCode || ve.Message != tc.wantMsg || ve.Path != pathEncryptLaunch {
					t.Fatalf("VendorError = %+v, want code=%q msg=%q path=%q", ve, tc.wantCode, tc.wantMsg, pathEncryptLaunch)
				}
				if !strings.Contains(err.Error(), tc.wantCode) || !strings.Contains(err.Error(), tc.wantMsg) {
					t.Fatalf("error string %q missing code or message", err.Error())
				}
			} else if !strings.Contains(err.Error(), "403") {
				t.Fatalf("error %q should report HTTP 403", err)
			}
		})
	}
}

func TestClassifyApp(t *testing.T) {
	tests := []struct {
		name       string
		appID      string
		body       string
		wantErr    bool
		wantListed bool
		wantState  string
		wantName   string
		wantType   int
		wantReason bool
	}{
		{
			name:      "invalid_appid",
			appID:     "not-an-appid",
			wantErr:   true,
			wantState: "invalid",
		},
		{
			name:       "unlisted_empty_apps",
			appID:      testAppID,
			body:       `{"code":0,"data":{"apps":{}},"msg":""}`,
			wantListed: false,
			wantState:  "unlisted",
			wantReason: true,
		},
		{
			name:       "unlisted_target_absent",
			appID:      testAppID,
			body:       `{"code":0,"data":{"apps":{"other":{"pkg_name":"wxabcdef0123456789","app_name":"Other","status":1,"game_type":2}}},"msg":""}`,
			wantListed: false,
			wantState:  "unlisted",
			wantReason: true,
		},
		{
			name:       "disabled_status_zero",
			appID:      testAppID,
			body:       `{"code":0,"data":{"apps":{"` + testAppID + `":{"pkg_name":"` + testAppID + `","app_name":"GrayTarget","status":0,"game_type":2}}},"msg":""}`,
			wantListed: false,
			wantState:  "unlisted",
			wantName:   "GrayTarget",
			wantType:   2,
			wantReason: true,
		},
		{
			name:       "unsupported_game_type",
			appID:      testAppID,
			body:       `{"code":0,"data":{"apps":{"` + testAppID + `":{"pkg_name":"` + testAppID + `","app_name":"OtherType","status":1,"game_type":1}}},"msg":""}`,
			wantListed: false,
			wantState:  "unlisted",
			wantName:   "OtherType",
			wantType:   1,
			wantReason: true,
		},
		{
			name:       "listed_game_type_2",
			appID:      testAppID,
			body:       `{"code":0,"data":{"apps":{"one":{"pkg_name":"` + testAppID + `","app_name":"MiniGame","status":1,"game_type":2}}},"msg":""}`,
			wantListed: true,
			wantState:  "listed",
			wantName:   "MiniGame",
			wantType:   2,
		},
		{
			name:       "listed_game_type_3",
			appID:      testAppID,
			body:       `{"code":0,"data":{"apps":{"` + testAppID + `":{"pkg_name":"` + testAppID + `","app_name":"茶颜悦色","status":1,"game_type":3}}},"msg":""}`,
			wantListed: true,
			wantState:  "listed",
			wantName:   "茶颜悦色",
			wantType:   3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.Header.Get("Ual-Access-Signature") != "" {
					t.Error("app detail request should not be signed")
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			got, err := newTestClient(srv.URL).ClassifyApp(context.Background(), Session{GUID: "guid"}, tc.appID)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Listed != tc.wantListed || got.State != tc.wantState || got.AppName != tc.wantName || got.GameType != tc.wantType {
				t.Fatalf("listing=%+v, want listed=%v state=%q name=%q type=%d", got, tc.wantListed, tc.wantState, tc.wantName, tc.wantType)
			}
			if tc.wantReason && got.Reason == "" {
				t.Fatal("expected non-empty unlisted reason")
			}
		})
	}
}

func TestMintEndToEndAndSignatureVerification(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), `\u0026`) {
			t.Error("HTML escaping altered request body")
		}
		switch r.URL.Path {
		case pathAppDetail:
			if r.Header.Get("Ual-Access-Signature") != "" {
				t.Error("get_app_detail must not send Ual-Access-Signature")
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"apps":{"one":{"pkg_name":"`+testAppID+`","status":1,"game_type":2,"app_name":"测试"}}}}`)
		case pathEncryptLaunch:
			wantSig := Sign(raw, r.Header.Get("Ual-Access-Timestamp"), encryptAccessSalt, encryptAccessKey, r.Header.Get("Ual-Access-Nonce"))
			if got := r.Header.Get("Ual-Access-Signature"); got != wantSig {
				t.Errorf("encrypt signature mismatch: got %q want %q", got, wantSig)
			}
			if !bytes.Contains(raw, []byte(`"entry_url":"?q=中文&x=1"`)) {
				t.Errorf("unexpected encrypt body: %s", raw)
			}
			_, _ = io.WriteString(w, `{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sess := Session{
		Cookie:      "fixture=1; accesstoken=secret-main-token",
		GUID:        "guid",
		OpenID:      "openid",
		AccessToken: "secret-sdk-token",
		Scope:       "snsapi_login%2Csnsapi_runtime_pcsdk",
	}
	res, err := newTestClient(srv.URL).Mint(context.Background(), sess, testAppID, "?q=中文&x=1")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || paths[0] != pathAppDetail || paths[1] != pathEncryptLaunch {
		t.Fatalf("unexpected call order: %v", paths)
	}
	wantCfg, _ := hex.DecodeString("0a12777830313233343536373839616263646566421c7b22726571756972655f68776e645f6e6f74696679223a747275657dda01280a12777864343439373733323862333665363437120249561a044441544122033132332a03544147")
	if !bytes.Equal(res.Config, wantCfg) || len(res.Field27) != 40 {
		t.Fatalf("cfg=%x len(f27)=%d", res.Config, len(res.Field27))
	}
	if res.Meta.AppID != testAppID || res.Meta.AppName != "测试" || res.Meta.GameType != 2 || res.Meta.EntryEmpty || res.Meta.ConfigBytes != len(wantCfg) || res.Meta.Field27Bytes != 40 {
		t.Fatalf("unexpected meta: %+v", res.Meta)
	}
	rawMeta, err := json.Marshal(res.Meta)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-main-token", "secret-sdk-token", "fixture=1"} {
		if bytes.Contains(rawMeta, []byte(secret)) {
			t.Fatalf("metadata leaked secret %q: %s", secret, rawMeta)
		}
	}
}

func TestMintMissingCatalogEntryRequiresProviderApproval(t *testing.T) {
	const absent = `{"code":0,"data":{"apps":{}}}`
	const approved = `{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`
	for _, tc := range []struct {
		name, detail, decision, wantErr string
	}{
		{"approved", absent, approved, ""},
		{"refused", absent, `{"code":-107}`, "code=-107"},
		{"incomplete", absent, `{"code":0}`, "invalid launch envelope"},
		{"catalog error", `{"code":-3}`, "", "code=-3"},
		{"invalid response", `{}`, "", "invalid app detail"},
		{"disabled", `{"code":0,"data":{"apps":{"one":{"pkg_name":"` + testAppID + `","status":0,"game_type":3}}}}`, "", "status=0"},
		{"unsupported", `{"code":0,"data":{"apps":{"one":{"pkg_name":"` + testAppID + `","status":1,"game_type":1}}}}`, "", "game_type=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == pathAppDetail {
					io.WriteString(w, tc.detail)
					return
				}
				var request map[string]string
				if tc.decision == "" || r.URL.Path != pathEncryptLaunch || json.NewDecoder(r.Body).Decode(&request) != nil || request["app_id"] != testAppID || request["entry_url"] != "pages/home" {
					t.Errorf("unexpected launch request %s %v", r.URL.Path, request)
				}
				io.WriteString(w, tc.decision)
			}))
			defer srv.Close()
			res, err := newTestClient(srv.URL).Mint(t.Context(), Session{Scope: requiredPCSDKScope}, testAppID, "pages/home")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || len(res.Config) != 0 {
					t.Fatalf("expected %q and no config, got %v, %d bytes", tc.wantErr, err, len(res.Config))
				}
				return
			}
			if err != nil || res.Meta.ListingState != "unlisted" || res.Meta.AppID != testAppID || !bytes.Contains(res.Config, []byte(testAppID)) || !bytes.Contains(res.Config, []byte("TAG")) {
				t.Fatalf("missing authorized configuration: %+v, %v", res.Meta, err)
			}
		})
	}
}

func TestMintRejectsMissingScopeAndLongEntry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case pathAppDetail:
			_, _ = io.WriteString(w, `{"code":0,"data":{"apps":{"one":{"pkg_name":"`+testAppID+`","status":1,"game_type":3}}}}`)
		case pathEncryptLaunch:
			_, _ = io.WriteString(w, `{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`)
		}
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	if _, err := c.Mint(context.Background(), Session{Scope: "snsapi_runtime_pcsdk"}, testAppID, strings.Repeat("x", maxEntryBytes+1)); err == nil {
		t.Fatal("expected error for entry > 4096 bytes")
	}
	if _, err := c.Mint(context.Background(), Session{Scope: "snsapi_login"}, testAppID, ""); err == nil {
		t.Fatal("expected error when snsapi_runtime_pcsdk scope is missing")
	}
}

func TestMintBufferCachedFreshAndValidation(t *testing.T) {
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != pathLoginBuffer {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		wantSig := Sign(raw, r.Header.Get("Ual-Access-Timestamp"), "", authAccessKey, r.Header.Get("Ual-Access-Nonce"))
		if got := r.Header.Get("Ual-Access-Signature"); got != wantSig {
			t.Errorf("login_buffer signature mismatch: got %q want %q", got, wantSig)
		}
		if !bytes.Contains(raw, []byte(`"sdk-token"`)) || bytes.Contains(raw, []byte(`"main-token"`)) {
			t.Errorf("wrong token namespace in body: %s", raw)
		}
		if !bytes.Contains(raw, []byte(`"mydevice"`)) {
			t.Errorf("user_id must be device_key, not guid: %s", raw)
		}
		_, _ = io.WriteString(w, `{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["bmV3LXRpY2tldA=="]}}}}`)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	sess := Session{
		Cookie:      "accesstoken=main-token",
		GUID:        "guid",
		DeviceKey:   "mydevice",
		AccessToken: "sdk-token",
		Scope:       "snsapi_runtime_pcsdk",
		LoginBuffer: "b2xkLXRpY2tldA==",
	}

	cached, err := c.MintBuffer(context.Background(), sess, false)
	if err != nil {
		t.Fatal(err)
	}
	if fetches.Load() != 0 || cached.LoginBuffer != "b2xkLXRpY2tldA==" {
		t.Fatalf("expected cached buffer without network call, got fetches=%d buf=%q", fetches.Load(), cached.LoginBuffer)
	}

	fresh, err := c.MintBuffer(context.Background(), sess, true)
	if err != nil {
		t.Fatal(err)
	}
	if fetches.Load() != 1 || fresh.LoginBuffer != "bmV3LXRpY2tldA==" || fresh.LoginSHA256 == cached.LoginSHA256 {
		t.Fatalf("fresh=%+v fetches=%d", fresh, fetches.Load())
	}

	// Invalid cached base64 must be rejected.
	bad := sess
	bad.LoginBuffer = "invalid!"
	if _, err := c.MintBuffer(context.Background(), bad, false); err == nil {
		t.Fatal("expected error for invalid base64 login buffer")
	}
}

func TestMintBufferDefaultsDeviceKeyAndRefreshesExpiredToken(t *testing.T) {
	var bufferCalls, refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case pathLoginBuffer:
			n := bufferCalls.Add(1)
			if !bytes.Contains(raw, []byte(`"user_id":{"value":["default"]}`)) {
				t.Errorf("expected default device key in body: %s", raw)
			}
			if n == 1 {
				if !bytes.Contains(raw, []byte(`"OLD_ACC"`)) {
					t.Errorf("first buffer call should use OLD_ACC: %s", raw)
				}
				_, _ = io.WriteString(w, `{"code":42001,"msg":"access_token expired"}`)
				return
			}
			if !bytes.Contains(raw, []byte(`"NEW_ACC"`)) {
				t.Errorf("retry buffer call should use NEW_ACC: %s", raw)
			}
			if !strings.Contains(r.Header.Get("Cookie"), "accesstoken=NEW_ACC") || !strings.Contains(r.Header.Get("Cookie"), "refreshtoken=NEW_REF") {
				t.Errorf("retry Cookie not updated: %q", r.Header.Get("Cookie"))
			}
			_, _ = io.WriteString(w, `{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["dGlja2V0"]}}}}`)
		case pathRefreshToken:
			refreshCalls.Add(1)
			wantSig := Sign(raw, r.Header.Get("Ual-Access-Timestamp"), encryptAccessSalt, encryptAccessKey, r.Header.Get("Ual-Access-Nonce"))
			if got := r.Header.Get("Ual-Access-Signature"); got != wantSig {
				t.Errorf("refresh signature mismatch: got %q want %q", got, wantSig)
			}
			_, _ = io.WriteString(w, `{"ret":0,"code":0,"user_info":{"access_token":"NEW_ACC","refresh_token":"NEW_REF","openid":"oid-1"}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	sess := Session{
		Cookie:       "openid=oid-1; accesstoken=OLD_ACC; refreshtoken=OLD_REF",
		GUID:         "guid-1",
		OpenID:       "oid-1",
		AccessToken:  "OLD_ACC",
		RefreshToken: "OLD_REF",
		LoginType:    "WX",
		Scope:        "snsapi_runtime_pcsdk",
	}
	res, err := c.MintBuffer(context.Background(), sess, true)
	if err != nil {
		t.Fatal(err)
	}
	if bufferCalls.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("bufferCalls=%d refreshCalls=%d, want 2 and 1", bufferCalls.Load(), refreshCalls.Load())
	}
	if !res.Refreshed || res.LoginBuffer != "dGlja2V0" || res.Session.AccessToken != "NEW_ACC" || res.Session.RefreshToken != "NEW_REF" {
		t.Fatalf("unexpected buffer result: %+v", res)
	}
}

func TestMintRefreshesExpiredTokenOnEncrypt(t *testing.T) {
	var encryptCalls, refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case pathAppDetail:
			_, _ = io.WriteString(w, `{"code":0,"data":{"apps":{"one":{"pkg_name":"`+testAppID+`","app_name":"App","status":1,"game_type":3}}}}`)
		case pathEncryptLaunch:
			if encryptCalls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"code":42001,"msg":"access_token expired"}`)
				return
			}
			if !strings.Contains(r.Header.Get("Cookie"), "accesstoken=NEW_ACC") {
				t.Errorf("retried encrypt call did not send refreshed cookie: %q", r.Header.Get("Cookie"))
			}
			_, _ = io.WriteString(w, `{"code":0,"encrypt_param":{"iv":"IV","data":"DATA","timestamp":"123","authtag":"TAG"}}`)
		case pathRefreshToken:
			refreshCalls.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "accesstoken", Value: "NEW_ACC"})
			_, _ = io.WriteString(w, `{"ret":0,"code":0,"user_info":{"openid":"oid-1"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sess := Session{
		Cookie:       "openid=oid-1; accesstoken=OLD_ACC; refreshtoken=OLD_REF",
		GUID:         "guid-1",
		OpenID:       "oid-1",
		AccessToken:  "OLD_ACC",
		RefreshToken: "OLD_REF",
		LoginType:    "WX",
		Scope:        "snsapi_runtime_pcsdk",
	}
	res, err := newTestClient(srv.URL).Mint(context.Background(), sess, testAppID, "")
	if err != nil {
		t.Fatal(err)
	}
	if encryptCalls.Load() != 2 || refreshCalls.Load() != 1 || !res.Refreshed || res.Session.AccessToken != "NEW_ACC" || res.Session.RefreshToken != "OLD_REF" {
		t.Fatalf("encryptCalls=%d refreshCalls=%d res=%+v", encryptCalls.Load(), refreshCalls.Load(), res)
	}
}

func TestMintBufferRefreshFailurePreservesBothVendorErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case pathLoginBuffer:
			_, _ = io.WriteString(w, `{"code":40001,"msg":"invalid credential"}`)
		case pathRefreshToken:
			_, _ = io.WriteString(w, `{"ret":0,"code":-109,"msg":"RC_PARAMS_INVALID"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sess := Session{
		AccessToken:  "BAD_ACC",
		RefreshToken: "BAD_REF",
		OpenID:       "oid",
		LoginType:    "WX",
		Scope:        "snsapi_runtime_pcsdk",
	}
	_, err := newTestClient(srv.URL).MintBuffer(context.Background(), sess, true)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	for _, want := range []string{"40001", "invalid credential", "-109", "RC_PARAMS_INVALID"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}
