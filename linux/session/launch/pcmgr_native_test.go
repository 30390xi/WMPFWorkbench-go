package launch

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wmpf-lab/session/account"
)

func TestPCMgrNativeLaunchDataAndLoginBuffer(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := pcmgrPublicKeyBase64
	pcmgrPublicKeyBase64 = base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PublicKey(&priv.PublicKey))
	defer func() { pcmgrPublicKeyBase64 = oldKey }()

	const (
		appID    = "wx0123456789abcdef"
		entry    = "pages/main/index?x=1"
		guidText = "0123456789abcdef0123456789abcdef"
		loginKey = "secret-login-key"
	)
	guidBytes, _ := hex.DecodeString(guidText)
	sessionKey := []byte("0123456789abcdef")
	sessionIV := []byte("0123456789ab")
	sessionID := []byte("12345678")

	bootstrapSeen, launchSeen, bufferSeen := false, false, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if len(raw) < pcmgrPacketHeader {
			t.Errorf("short packet %d", len(raw))
			http.Error(w, "short", 400)
			return
		}
		cmd := binary.BigEndian.Uint16(raw[2:4])
		seq := binary.BigEndian.Uint32(raw[12:16])
		switch cmd {
		case pcmgrCmdBootstrap:
			bootstrapSeen = true
			auth, derr := rsa.DecryptPKCS1v15(rand.Reader, priv, raw[pcmgrPacketHeader:])
			if derr != nil {
				t.Errorf("bootstrap decrypt: %v", derr)
				http.Error(w, "bad", 400)
				return
			}
			p := 4
			if binary.BigEndian.Uint32(auth[:4]) != 5 {
				t.Errorf("bootstrap count != 5")
			}
			key := readTestBlob(t, auth, &p, 1)
			iv := readTestBlob(t, auth, &p, 2)
			if len(key) != 16 || len(iv) != 12 {
				t.Errorf("bootstrap key/iv = %d/%d", len(key), len(iv))
			}
			if p+3 > len(auth) || auth[p] != 3 || auth[p+1] != 6 || auth[p+2] != 1 {
				t.Errorf("bootstrap seq field marker")
			}
			p += 3
			if gotSeq := binary.LittleEndian.Uint32(auth[p : p+4]); gotSeq != seq {
				t.Errorf("bootstrap seq = %d, want %d", gotSeq, seq)
			}
			p += 4
			if p+3 > len(auth) || auth[p] != 4 || auth[p+1] != 8 || auth[p+2] != 1 {
				t.Errorf("bootstrap fixed8 marker")
			}
			p += 3 + 8
			guid := readTestBlob(t, auth, &p, 5)
			if string(guid) != string(guidBytes) {
				t.Errorf("bootstrap guid mismatch")
			}
			if p != len(auth) {
				t.Errorf("bootstrap trailing %d", len(auth)-p)
			}
			var kv []byte
			kv = binary.BigEndian.AppendUint32(kv, 4)
			kv = appendTestKV(kv, "ret", []byte{0, 0, 0, 0})
			kv = appendTestKV(kv, "session_key", sessionKey)
			kv = appendTestKV(kv, "session_aes_iv", sessionIV)
			kv = appendTestKV(kv, "session_id", sessionID)
			w.Write(sealTestResponse(cmd, seq, key, iv, kv))
		case pcmgrCmdLaunchData:
			launchSeen = true
			plain, derr := openTestRequest(raw, sessionKey, sessionIV, cmd, seq)
			if derr != nil {
				t.Errorf("open launch request: %v", derr)
				http.Error(w, "bad", 400)
				return
			}
			req := parseTestRequest(t, cmd, seq, plain)
			if req.text(1) != appID || req.text(2) != entry {
				t.Errorf("20158 request appid=%q entry=%q", req.text(1), req.text(2))
			}
			inner := pcmgrPBField(3, []byte(pcmgrTicketHostAppID))
			inner = append(inner, pcmgrPBField(4, []byte("IV"))...)
			inner = append(inner, pcmgrPBField(5, []byte("DATA"))...)
			inner = append(inner, pcmgrPBField(6, []byte("123"))...)
			inner = append(inner, pcmgrPBField(7, []byte("TAG"))...)
			w.Write(sealTestResponse(cmd, seq, sessionKey, sessionIV, testResponseEnvelope(cmd, seq, inner)))
		case pcmgrCmdLoginBuffer:
			bufferSeen = true
			plain, derr := openTestRequest(raw, sessionKey, sessionIV, cmd, seq)
			if derr != nil {
				t.Errorf("open buffer request: %v", derr)
				http.Error(w, "bad", 400)
				return
			}
			req := parseTestRequest(t, cmd, seq, plain)
			if req.ints[1] != 42 || req.text(2) != loginKey || req.text(3) != guidText {
				t.Errorf("20138 request account=%d key=%q guid=%q", req.ints[1], req.text(2), req.text(3))
			}
			ticketBytes := pcmgrPBField(1, []byte("one"))
			ticketBytes = append(ticketBytes, pcmgrPBField(2, []byte("two"))...)
			ticketBytes = append(ticketBytes, pcmgrPBField(3, []byte(pcmgrTicketHostAppID))...)
			ticket := base64.StdEncoding.EncodeToString(ticketBytes)
			inner := pcmgrPBField(3, []byte(ticket))
			w.Write(sealTestResponse(cmd, seq, sessionKey, sessionIV, testResponseEnvelope(cmd, seq, inner)))
		default:
			t.Errorf("unexpected command %d", cmd)
			http.Error(w, "cmd", 400)
		}
	}))
	defer srv.Close()

	store := t.TempDir()
	accountJSON := `{"schema":2,"account":{"provider":"pcmgr","identity":"pcmgr:42","openid":"","nick_name":"PC","device":"default","session":{"launch_buffer":"bGF1bmNo","credentials":{"provider":"pcmgr","cookies":[],"extra":{"account_id":"42","loginkey":"` + loginKey + `","client_guid":"` + guidText + `"}}}}}`
	if err := os.WriteFile(filepath.Join(store, "account.json"), []byte(accountJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	acct, err := account.Load(store)
	if err != nil {
		t.Fatal(err)
	}
	client := New(WithEndpoint(srv.URL))
	client.PcmgrEndpoint = srv.URL
	res, err := client.MintLaunchForAccount(context.Background(), acct, appID, entry)
	if err != nil {
		t.Fatalf("MintLaunchForAccount pcmgr: %v", err)
	}
	if !bootstrapSeen || !launchSeen || bufferSeen {
		t.Fatalf("seen bootstrap=%v launch=%v buffer=%v", bootstrapSeen, launchSeen, bufferSeen)
	}
	if res.Meta.Provider != "pcmgr" || res.Meta.ListingState != "listed" || res.Meta.GameType != 3 {
		t.Fatalf("meta = %+v", res.Meta)
	}
	cfg := string(res.Config)
	for _, want := range []string{appID, pcmgrTicketHostAppID, "IV", "DATA", "123", "TAG"} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("config missing %q", want)
		}
	}
	rawMed, _ := json.Marshal(res.Meta)
	if strings.Contains(string(rawMed), loginKey) {
		t.Fatalf("metadata leaked login key")
	}
	ticket, err := client.LoginTicketForAccount(context.Background(), acct)
	if err != nil {
		t.Fatalf("LoginTicketForAccount pcmgr: %v", err)
	}
	if !bufferSeen {
		t.Fatal("20138 was not called")
	}
	decoded, err := base64.StdEncoding.DecodeString(ticket)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parsePCMgrPBMessage(decoded)
	if err != nil || parsed.text(3) != pcmgrTicketHostAppID {
		t.Fatalf("ticket = %q parsed=%v err=%v", ticket, parsed, err)
	}
}

func readTestBlob(t *testing.T, b []byte, p *int, wantTag byte) []byte {
	t.Helper()
	if *p+7 > len(b) || b[*p] != wantTag || b[*p+1] != 14 || b[*p+2] != 1 {
		t.Fatalf("blob tag %d malformed at %d", wantTag, *p)
	}
	n := int(binary.BigEndian.Uint32(b[*p+3 : *p+7]))
	*p += 7
	if n < 0 || *p+n > len(b) {
		t.Fatalf("blob tag %d length %d", wantTag, n)
	}
	v := append([]byte(nil), b[*p:*p+n]...)
	*p += n
	return v
}

func appendTestKV(out []byte, name string, value []byte) []byte {
	out = binary.BigEndian.AppendUint16(out, uint16(len(name)))
	out = append(out, name...)
	out = append(out, 14, 0)
	out = binary.BigEndian.AppendUint32(out, uint32(len(value)))
	return append(out, value...)
}

func sealTestResponse(cmd uint16, seq uint32, key, iv, body []byte) []byte {
	plain := make([]byte, pcmgrInnerHeader)
	binary.BigEndian.PutUint16(plain[0:2], 11)
	binary.BigEndian.PutUint16(plain[2:4], cmd)
	binary.BigEndian.PutUint32(plain[4:8], seq)
	binary.BigEndian.PutUint32(plain[8:12], uint32(pcmgrInnerHeader+len(body)))
	plain = append(plain, body...)
	gcm, _ := pcmgrGCM(key)
	sealed := gcm.Seal(nil, pcmgrNonce(iv, seq, true), plain, nil)
	header := pcmgrMakePacketHeader(cmd, seq, pcmgrPacketHeader+len(sealed)-16)
	copy(header[24:40], sealed[len(sealed)-16:])
	return append(header, sealed[:len(sealed)-16]...)
}

func parseTestRequest(t *testing.T, cmd uint16, seq uint32, plain []byte) *pcmgrPBMessage {
	t.Helper()
	body, err := parsePCMgrPBMessage(plain)
	if err != nil {
		t.Fatalf("parse request envelope: %v", err)
	}
	if body.ints[1] != uint64(seq) || body.ints[2] != uint64(cmd) {
		t.Fatalf("request seq/cmd = %d/%d, want %d/%d", body.ints[1], body.ints[2], seq, cmd)
	}
	req, ok := body.blobs[4]
	if !ok {
		t.Fatal("request missing payload")
	}
	message, err := parsePCMgrPBMessage(req)
	if err != nil {
		t.Fatalf("parse request payload: %v", err)
	}
	return message
}

func testResponseEnvelope(cmd uint16, seq uint32, data []byte) []byte {
	body := pcmgrPBVarint(1, uint64(seq))
	body = append(body, pcmgrPBField(4, data)...)
	env := pcmgrPBVarint(2, uint64(cmd))
	env = append(env, pcmgrPBField(3, body)...)
	return env
}

func openTestRequest(raw, key, iv []byte, cmd uint16, seq uint32) ([]byte, error) {
	if len(raw) < pcmgrPacketHeader {
		return nil, io.ErrUnexpectedEOF
	}
	ciphertext := append([]byte(nil), raw[pcmgrPacketHeader:]...)
	ciphertext = append(ciphertext, raw[24:40]...)
	gcm, err := pcmgrGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, pcmgrNonce(iv, seq, false), ciphertext, nil)
	if err != nil {
		return nil, err
	}
	if len(plain) < pcmgrInnerHeader {
		return nil, io.ErrUnexpectedEOF
	}
	return plain[pcmgrInnerHeader:], nil
}
