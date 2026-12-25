package launch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPcmgrPostRetriesTransportEOF(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijacking not supported")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close()
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte{0xde, 0xad, 0xbe, 0xef})
	}))
	defer srv.Close()

	got, err := pcmgrPost(context.Background(), srv.Client(), srv.URL, []byte("packet"))
	if err != nil {
		t.Fatalf("pcmgrPost failed after transient EOFs: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}
	if len(got) != 4 || got[0] != 0xde {
		t.Fatalf("unexpected response: %x", got)
	}
}

func TestPcmgrPostDoesNotRetryHTTPError(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	_, err := pcmgrPost(context.Background(), srv.Client(), srv.URL, []byte("packet"))
	if err == nil || err.Error() != "PC Manager HTTP 502" {
		t.Fatalf("expected HTTP 502, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("HTTP error must not retry, got %d attempts", attempts)
	}
}
