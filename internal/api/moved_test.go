package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func upload(t *testing.T, c *Client) error {
	t.Helper()
	return c.Upload(context.Background(), Upload{
		Path: "a.txt", SHA256: "00", Mtime: time.Unix(0, 0), Size: 3, Body: io.NopCloser(stringReader("abc")),
	})
}

type stringReader string

func (s stringReader) Read(p []byte) (int, error) {
	if len(s) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s)
	return n, nil
}

func TestHeartbeatRedirectMovesClient(t *testing.T) {
	var uploadsAtB atomic.Int32
	var tokenAtB atomic.Value
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connectors/v1/heartbeat":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/connectors/v1/files":
			uploadsAtB.Add(1)
			tokenAtB.Store(r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer b.Close()
	var uploadsAtA atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/connectors/v1/files" {
			uploadsAtA.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
		}
		http.Redirect(w, r, b.URL+r.URL.Path, http.StatusPermanentRedirect)
	}))
	defer a.Close()

	c, err := New(a.URL, "ksat_t")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var moved []string
	c.SetOnMoved(func(u string) { mu.Lock(); moved = append(moved, u); mu.Unlock() })

	// A redirect on an upload is a transient error and never reaches the token to B.
	err = upload(t, c)
	if e, ok := err.(*Error); !ok || e.Status != http.StatusPermanentRedirect || e.Revoked() || e.Rejected() || e.Quota() {
		t.Fatalf("upload redirect: got %v, want plain transient *Error 308", err)
	}
	if uploadsAtB.Load() != 0 {
		t.Fatal("B saw an upload before the heartbeat move")
	}

	if _, err := c.Heartbeat(context.Background(), "1", nil); err != nil {
		t.Fatalf("heartbeat after move: %v", err)
	}
	mu.Lock()
	if len(moved) != 1 || moved[0] != b.URL {
		t.Fatalf("callback got %v, want [%s]", moved, b.URL)
	}
	mu.Unlock()

	if err := upload(t, c); err != nil {
		t.Fatalf("upload after move: %v", err)
	}
	if uploadsAtB.Load() != 1 || tokenAtB.Load() != "Bearer ksat_t" {
		t.Fatalf("B uploads=%d token=%v", uploadsAtB.Load(), tokenAtB.Load())
	}
	if uploadsAtA.Load() != 1 { // only the first attempt, before the move
		t.Fatalf("A saw %d uploads, want 1", uploadsAtA.Load())
	}
}

func TestHeartbeatRedirectRefusals(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		loc     func(b string) string
		wantErr error
	}{
		{"302", http.StatusFound, func(b string) string { return b + "/connectors/v1/heartbeat" }, nil},
		{"307", http.StatusTemporaryRedirect, func(b string) string { return b + "/connectors/v1/heartbeat" }, nil},
		{"http non-loopback", http.StatusPermanentRedirect, func(string) string { return "http://example.com/connectors/v1/heartbeat" }, nil},
		{"other path", http.StatusPermanentRedirect, func(b string) string { return b + "/elsewhere" }, nil},
		{"suffix only", http.StatusPermanentRedirect, func(b string) string { return b + "/connectors/v1/heartbeat/x" }, nil},
		{"query", http.StatusPermanentRedirect, func(b string) string { return b + "/connectors/v1/heartbeat?x=1" }, nil},
		{"fragment", http.StatusPermanentRedirect, func(b string) string { return b + "/connectors/v1/heartbeat#f" }, nil},
		{"empty", http.StatusPermanentRedirect, func(string) string { return "" }, nil},
		{"cross-domain", http.StatusPermanentRedirect, func(b string) string {
			u, _ := url.Parse(b)
			return "http://localhost:" + u.Port() + "/connectors/v1/heartbeat"
		}, ErrMovedToOtherSite},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hitsAtB atomic.Int32
			b := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hitsAtB.Add(1) }))
			defer b.Close()
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if loc := tc.loc(b.URL); loc != "" {
					w.Header().Set("Location", loc)
				}
				w.WriteHeader(tc.status)
			}))
			defer a.Close()
			c, err := New(a.URL, "ksat_t")
			if err != nil {
				t.Fatal(err)
			}
			called := false
			c.SetOnMoved(func(string) { called = true })
			if _, err := c.Heartbeat(context.Background(), "1", nil); err == nil {
				t.Fatal("want an error")
			} else if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if called || c.currentBase() != a.URL+mountPath || hitsAtB.Load() != 0 {
				t.Fatalf("client moved: called=%v base=%s hitsAtB=%d", called, c.currentBase(), hitsAtB.Load())
			}
		})
	}
}

func TestHeartbeatMoveNeedsConfirmationFromNewHost(t *testing.T) {
	cases := map[string]func(b *httptest.Server){
		"500":    func(*httptest.Server) {},
		"closed": func(b *httptest.Server) { b.Close() },
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer b.Close()
			var uploadsAtA atomic.Int32
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/connectors/v1/files" {
					uploadsAtA.Add(1)
					w.WriteHeader(http.StatusCreated)
					return
				}
				http.Redirect(w, r, b.URL+r.URL.Path, http.StatusPermanentRedirect)
			}))
			defer a.Close()
			c, err := New(a.URL, "ksat_t")
			if err != nil {
				t.Fatal(err)
			}
			called := false
			c.SetOnMoved(func(string) { called = true })
			prepare(b)
			_, err = c.Heartbeat(context.Background(), "1", nil)
			if err == nil {
				t.Fatal("want an error")
			}
			if e, ok := err.(*Error); name == "500" && (!ok || e.Status != http.StatusInternalServerError) {
				t.Fatalf("want the 500 of the new host, got %v", err)
			}
			if called {
				t.Fatal("callback ran without confirmation")
			}
			if err := upload(t, c); err != nil || uploadsAtA.Load() != 1 {
				t.Fatalf("upload must still go to A: err=%v uploadsAtA=%d", err, uploadsAtA.Load())
			}
		})
	}
}

func TestSameSite(t *testing.T) {
	cases := []struct {
		oldHost, newHost string
		want             bool
	}{
		{"app.example.com", "app.example.com", true},
		{"App.Example.com", "app.example.COM", true},
		{"app.example.com", "app2.example.com", true},
		{"example.com", "www.example.com", true},
		{"example.com", "evil.com", false},
		{"app.example.co.uk", "other.co.uk", false},
		{"app.example.com", "example.com.evil.net", false},
		{"a.github.io", "b.github.io", false},
		{"127.0.0.1", "localhost", false},
		{"127.0.0.1", "127.0.0.1", true},
		{"localhost", "example.com", false},
	}
	for _, tc := range cases {
		if got := sameSite(tc.oldHost, tc.newHost); got != tc.want {
			t.Errorf("sameSite(%q, %q) = %v, want %v", tc.oldHost, tc.newHost, got, tc.want)
		}
	}
}
