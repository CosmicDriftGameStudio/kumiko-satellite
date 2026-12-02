package status

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/syncer"
)

type fakeSource struct {
	retries int
	snap    *syncer.Snapshot
}

func (f *fakeSource) Snapshot() syncer.Snapshot {
	if f.snap != nil {
		return *f.snap
	}
	return syncer.Snapshot{State: syncer.StateError, Done: 12, Total: 340, Current: "a.pdf", LastError: "<b>boom</b>",
		Events: []syncer.Event{{Message: "neu"}, {Message: "alt"}}}
}
func (f *fakeSource) Retry() { f.retries++ }

const testSecret = "test-secret"

// testCookie is the session ID of the handler built last; tests run one after another.
var testCookie string

// testHandler builds a handler and logs a browser in, so do() can send the cookie.
func testHandler(src Source) (http.Handler, error) {
	return newTestHandler(Options{
		Version: "1.0", Secret: testSecret, Port: 8765, Source: func() Source { return src },
		AppURL: func() string { return "https://app.example.com" },
	})
}

func newTestHandler(opt Options) (http.Handler, error) {
	s, err := newServer(opt)
	if err != nil {
		return nil, err
	}
	if testCookie, err = s.newSession(); err != nil {
		return nil, err
	}
	return s.handler(), nil
}

// noCookie marks a request that must reach the handler without the session cookie.
const noCookie = "X-Test-No-Cookie"

func do(t *testing.T, h http.Handler, method, host, target string, hdr map[string]string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(method, target, body)
	r.Host = host
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if _, skip := hdr[noCookie]; !skip {
		r.AddCookie(&http.Cookie{Name: "ksat_session_8765", Value: testCookie})
	}
	for k, v := range hdr {
		if k != noCookie {
			r.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHostCheck(t *testing.T) {
	h, _ := testHandler(&fakeSource{})
	for host, want := range map[string]int{
		"127.0.0.1:8765": 200, "localhost:8765": 200,
		"evil.example.com": 403, "evil.example.com:8765": 403, "127.0.0.1": 403, "127.0.0.1.evil.com:80": 403,
	} {
		if got := do(t, h, "GET", host, "/", nil, nil).Code; got != want {
			t.Errorf("host %q: got %d want %d", host, got, want)
		}
	}
}

func TestPageContent(t *testing.T) {
	h, _ := testHandler(&fakeSource{})
	body := do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String()
	for _, want := range []string{"12 of 340", "a.pdf", "Retry", "&lt;b&gt;boom&lt;/b&gt;", `data-refresh="5"`, "<script nonce="} {
		if !strings.Contains(body, want) {
			t.Errorf("page misses %q", want)
		}
	}
	if strings.Index(body, "neu") > strings.Index(body, "alt") {
		t.Error("newest event must come first")
	}
}

func TestRetryNeedsTokenAndOrigin(t *testing.T) {
	src := &fakeSource{}
	h, _ := testHandler(src)
	host := "127.0.0.1:8765"
	origin := map[string]string{"Origin": "http://" + host}

	if c := do(t, h, "POST", host, "/retry", origin, url.Values{}).Code; c != 403 {
		t.Errorf("POST without token: %d", c)
	}
	if c := do(t, h, "POST", host, "/retry", origin, url.Values{"token": {"wrong"}}).Code; c != 403 {
		t.Errorf("POST with wrong token: %d", c)
	}
	page := do(t, h, "GET", host, "/", nil, nil).Body.String()
	i := strings.Index(page, `name="token" value="`) + len(`name="token" value="`)
	token := page[i : i+strings.Index(page[i:], `"`)]
	form := url.Values{"token": {token}}

	if c := do(t, h, "POST", host, "/retry", nil, form).Code; c != 403 {
		t.Errorf("POST without Origin: %d", c)
	}
	if c := do(t, h, "POST", host, "/retry", map[string]string{"Origin": "http://evil.example.com"}, form).Code; c != 403 {
		t.Errorf("POST with foreign Origin: %d", c)
	}
	if src.retries != 0 {
		t.Fatal("rejected requests must not retry")
	}
	if c := do(t, h, "POST", host, "/retry", origin, form).Code; c != 303 || src.retries != 1 {
		t.Errorf("valid POST: code %d retries %d", c, src.retries)
	}
	if c := do(t, h, "POST", "evil.example.com", "/retry", map[string]string{"Origin": "http://evil.example.com"}, form).Code; c != 403 {
		t.Errorf("POST with foreign host: %d", c)
	}
}

func TestValidateAddr(t *testing.T) {
	for addr, ok := range map[string]bool{"127.0.0.1:8765": true, "localhost:1": true, "[::1]:80": true, "0.0.0.0:8765": false, ":8765": false, "192.168.1.5:80": false} {
		if (ValidateAddr(addr) == nil) != ok {
			t.Errorf("%s: want ok=%v", addr, ok)
		}
	}
}

func TestStatesQuotaRevokedChecking(t *testing.T) {
	get := func(snap syncer.Snapshot) string {
		h, _ := testHandler(&fakeSource{snap: &snap})
		return do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String()
	}
	q := get(syncer.Snapshot{State: syncer.StateQuota, LastError: "voll"})
	for _, want := range []string{"Paused: storage in the app is full", `class="pill warn"`, "admin", "Retry"} {
		if !strings.Contains(q, want) {
			t.Errorf("quota page misses %q", want)
		}
	}
	r := get(syncer.Snapshot{State: syncer.StateRevoked})
	for _, want := range []string{"Device revoked", "kumiko-satellite pair --url https://app.example.com"} {
		if !strings.Contains(r, want) {
			t.Errorf("revoked page misses %q", want)
		}
	}
	if strings.Contains(r, "Retry") || strings.Contains(r, "/retry") {
		t.Error("revoked page must hide the retry button")
	}
	c := get(syncer.Snapshot{State: syncer.StateChecking, Checking: 3})
	if !strings.Contains(c, "Checking new files") || strings.Contains(c, "Up to date") || !strings.Contains(c, "Being checked") {
		t.Error("checking page wrong")
	}
	if e := get(syncer.Snapshot{State: syncer.StateError}); !strings.Contains(e, "pill bad") || !strings.Contains(e, "</span> Error</span>") || !strings.Contains(e, "Retry") {
		t.Error("plain error stays red with retry")
	}
}

func TestRetryButtonOnlyWhereItHelps(t *testing.T) {
	cases := []struct {
		name string
		snap syncer.Snapshot
		want bool
	}{
		{"idle", syncer.Snapshot{State: syncer.StateIdle}, false},
		{"idle with failed", syncer.Snapshot{State: syncer.StateIdle, Failed: 1}, true},
		{"checking", syncer.Snapshot{State: syncer.StateChecking, Checking: 2}, false},
		{"syncing", syncer.Snapshot{State: syncer.StateSyncing}, false},
		{"error", syncer.Snapshot{State: syncer.StateError}, true},
		{"quota", syncer.Snapshot{State: syncer.StateQuota}, true},
		{"revoked", syncer.Snapshot{State: syncer.StateRevoked, Failed: 1}, false},
	}
	for _, c := range cases {
		snap := c.snap
		h, _ := testHandler(&fakeSource{snap: &snap})
		body := do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String()
		if got := strings.Contains(body, `action="/retry"`); got != c.want {
			t.Errorf("%s: retry button shown = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRevokedHidesProgressAndCounters(t *testing.T) {
	snap := syncer.Snapshot{State: syncer.StateRevoked, Queued: 1, Done: 0, Total: 1, Current: "a.pdf"}
	h, _ := testHandler(&fakeSource{snap: &snap})
	body := do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String()
	for _, bad := range []string{"<progress", "0 of 1", "Waiting", "Current file"} {
		if strings.Contains(body, bad) {
			t.Errorf("revoked page must not show %q", bad)
		}
	}
	if !strings.Contains(body, "kumiko-satellite pair --url") || !strings.Contains(body, "Log") {
		t.Error("revoked page keeps hint and log")
	}
}

func TestRejectedStateIsWarningWithHintAndCounts(t *testing.T) {
	snap := syncer.Snapshot{State: syncer.StateRejected, Done: 2, Total: 2, Failed: 2, Rejected: 2}
	h, _ := testHandler(&fakeSource{snap: &snap})
	body := do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String()
	for _, want := range []string{`class="pill warn"`, "Some files were rejected by the app", "Replace or fix them in the folder", "2 of 2 files delivered, 2 rejected", `action="/retry"`, "<dt>Rejected</dt>"} {
		if !strings.Contains(body, want) {
			t.Errorf("rejected page misses %q", want)
		}
	}
	if strings.Contains(body, "pill bad") {
		t.Error("rejected must not be red")
	}
}

func TestQuitNeedsSessionAndRunsCallback(t *testing.T) {
	calls := 0
	h, err := newTestHandler(Options{
		Version: "1.0", Secret: testSecret, Port: 8765, Source: func() Source { return &fakeSource{} },
		Quit: func() { calls++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	host := "127.0.0.1:8765"
	origin := map[string]string{"Origin": "http://" + host}

	anon := map[string]string{"Origin": "http://" + host, noCookie: "1"}
	if c := do(t, h, "POST", host, "/quit", anon, url.Values{"token": {"x"}}).Code; c != 401 {
		t.Errorf("POST without session: %d", c)
	}
	if c := do(t, h, "GET", host, "/quit", map[string]string{noCookie: "1"}, nil).Code; c != 401 {
		t.Errorf("GET without session: %d", c)
	}
	if calls != 0 {
		t.Fatal("rejected requests must not quit")
	}

	confirm := do(t, h, "GET", host, "/quit", nil, nil)
	if confirm.Code != 200 || !strings.Contains(confirm.Body.String(), "Sync stops until the satellite is started again") {
		t.Fatalf("confirm page: %d", confirm.Code)
	}
	body := confirm.Body.String()
	i := strings.Index(body, `name="token" value="`) + len(`name="token" value="`)
	form := url.Values{"token": {body[i : i+strings.Index(body[i:], `"`)]}}

	if c := do(t, h, "POST", host, "/quit", origin, url.Values{"token": {"wrong"}}).Code; c != 403 || calls != 0 {
		t.Errorf("wrong token: code %d calls %d", c, calls)
	}
	res := do(t, h, "POST", host, "/quit", origin, form)
	if res.Code != 200 || !strings.Contains(res.Body.String(), "Satellite stopped. You can close this window.") || calls != 1 {
		t.Errorf("valid POST: code %d calls %d", res.Code, calls)
	}
}

func TestQuitLinkOnlyWithCallback(t *testing.T) {
	h, _ := testHandler(&fakeSource{})
	if body := do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String(); strings.Contains(body, "Quit satellite") {
		t.Error("no Quit callback, no button")
	}
	h, _ = newTestHandler(Options{Version: "1", Secret: testSecret, Port: 8765, Source: func() Source { return &fakeSource{} }, Quit: func() {}})
	if body := do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String(); !strings.Contains(body, `href="/quit"`) {
		t.Error("Quit callback shows the button")
	}
}

func updateHandler(t *testing.T, u *UpdateOptions) http.Handler {
	t.Helper()
	h, err := newTestHandler(Options{
		Version: "1.0", Secret: testSecret, Port: 8765, Source: func() Source { return &fakeSource{} }, Update: u,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestUpdateButtonAndStart(t *testing.T) {
	starts := 0
	var startErr error
	h := updateHandler(t, &UpdateOptions{
		Available: func() (string, bool) { return "0.3.0", true },
		Start:     func(string) error { starts++; return startErr },
	})
	host := "127.0.0.1:8765"
	origin := map[string]string{"Origin": "http://" + host}
	body := do(t, h, "GET", host, "/", nil, nil).Body.String()
	if !strings.Contains(body, "Version 0.3.0 is available") || !strings.Contains(body, "Update now") {
		t.Fatal("update notice with button expected")
	}
	form := updateForm(t, h, host)

	anon := map[string]string{"Origin": "http://" + host, noCookie: "1"}
	if c := do(t, h, "POST", host, "/update", anon, form).Code; c != 401 {
		t.Errorf("without session: %d", c)
	}
	if c := do(t, h, "POST", host, "/update", origin, url.Values{"token": {"wrong"}}).Code; c != 403 {
		t.Errorf("wrong token: %d", c)
	}
	if starts != 0 {
		t.Fatal("rejected requests must not start the update")
	}
	res := do(t, h, "POST", host, "/update", origin, form)
	if res.Code != 200 || starts != 1 || !strings.Contains(res.Body.String(), "Updating to 0.3.0. The satellite restarts in a few seconds.") {
		t.Errorf("valid POST: code %d starts %d", res.Code, starts)
	}

	startErr = errors.New("checksum mismatch")
	do(t, h, "POST", host, "/update", origin, form)
	if page := do(t, h, "GET", host, "/", nil, nil).Body.String(); !strings.Contains(page, "Update failed: checksum mismatch") {
		t.Error("failed update must show its error on the status page")
	}
}

func TestNoUpdateNoButton(t *testing.T) {
	for name, u := range map[string]*UpdateOptions{
		"nil options": nil,
		"no update":   {Available: func() (string, bool) { return "", false }, Start: func(string) error { return nil }},
	} {
		h := updateHandler(t, u)
		if body := do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String(); strings.Contains(body, "Update now") || strings.Contains(body, "is available") {
			t.Errorf("%s: no button expected", name)
		}
	}
	h := updateHandler(t, &UpdateOptions{Available: func() (string, bool) { return "0.3.0", true }, PageURL: "https://example.test/rel"})
	body := do(t, h, "GET", "127.0.0.1:8765", "/", nil, nil).Body.String()
	if strings.Contains(body, "Update now") || !strings.Contains(body, `href="https://example.test/rel"`) {
		t.Error("without Start only the release link shows")
	}
	if c := do(t, h, "POST", "127.0.0.1:8765", "/update", map[string]string{"Origin": "http://127.0.0.1:8765"}, url.Values{}).Code; c != 404 && c != 405 {
		t.Errorf("no update route without Start: %d", c)
	}
}

func updateForm(t *testing.T, h http.Handler, host string) url.Values {
	t.Helper()
	body := do(t, h, "GET", host, "/", nil, nil).Body.String()
	i := strings.Index(body, `action="/update"`)
	if i < 0 {
		t.Fatal("update form expected")
	}
	body = body[i:]
	i = strings.Index(body, `name="token" value="`) + len(`name="token" value="`)
	token := body[i : i+strings.Index(body[i:], `"`)]
	i = strings.Index(body, `name="version" value="`) + len(`name="version" value="`)
	return url.Values{"token": {token}, "version": {body[i : i+strings.Index(body[i:], `"`)]}}
}

func TestSecondUpdatePostWhileRunningIsIgnored(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	h := updateHandler(t, &UpdateOptions{
		Available: func() (string, bool) { return "0.3.0", true },
		Start:     func(string) error { close(entered); <-release; return nil },
	})
	host := "127.0.0.1:8765"
	origin := map[string]string{"Origin": "http://" + host}
	form := updateForm(t, h, host)

	done := make(chan struct{})
	go func() {
		defer close(done)
		do(t, h, "POST", host, "/update", origin, form)
	}()
	<-entered

	if c := do(t, h, "POST", host, "/update", origin, form).Code; c != http.StatusSeeOther {
		t.Errorf("second POST: got %d want 303", c)
	}
	page := do(t, h, "GET", host, "/", nil, nil).Body.String()
	if strings.Contains(page, "Update failed") {
		t.Error("second POST must not show an error")
	}
	if strings.Contains(page, `action="/update"`) || !strings.Contains(page, "Updating to 0.3.0") {
		t.Error("status page must show the running update instead of the button")
	}
	close(release)
	<-done
}

func TestUpdateButtonReturnsAfterFailedStart(t *testing.T) {
	h := updateHandler(t, &UpdateOptions{
		Available: func() (string, bool) { return "0.3.0", true },
		Start:     func(string) error { return errors.New("checksum mismatch") },
	})
	host := "127.0.0.1:8765"
	form := updateForm(t, h, host)
	do(t, h, "POST", host, "/update", map[string]string{"Origin": "http://" + host}, form)
	page := do(t, h, "GET", host, "/", nil, nil).Body.String()
	if !strings.Contains(page, `action="/update"`) || strings.Contains(page, "Updating to") {
		t.Error("after a failed update the button is back")
	}
}

func TestUpdatePostPassesTheOfferedVersionAndIgnoresWhenNoneIsOffered(t *testing.T) {
	var mu sync.Mutex
	version, ok := "0.3.0", true
	var started []string
	h := updateHandler(t, &UpdateOptions{
		Available: func() (string, bool) { mu.Lock(); defer mu.Unlock(); return version, ok },
		Start:     func(v string) error { started = append(started, v); return nil },
	})
	host := "127.0.0.1:8765"
	origin := map[string]string{"Origin": "http://" + host}
	form := updateForm(t, h, host)
	do(t, h, "POST", host, "/update", origin, form)

	mu.Lock()
	version, ok = "", false
	mu.Unlock()
	res := do(t, h, "POST", host, "/update", origin, form)
	if res.Code != http.StatusSeeOther || strings.Contains(res.Body.String(), "Updating to") {
		t.Errorf("no offer: code %d body %q", res.Code, res.Body.String())
	}
	if len(started) != 1 || started[0] != "0.3.0" {
		t.Errorf("Start calls = %v", started)
	}
}

func TestUpdatePostWithOutdatedVersionIsNotStarted(t *testing.T) {
	var mu sync.Mutex
	version := "0.3.0"
	starts := 0
	h := updateHandler(t, &UpdateOptions{
		Available: func() (string, bool) { mu.Lock(); defer mu.Unlock(); return version, true },
		Start:     func(string) error { starts++; return nil },
	})
	host := "127.0.0.1:8765"
	form := updateForm(t, h, host)
	mu.Lock()
	version = "0.4.0"
	mu.Unlock()
	res := do(t, h, "POST", host, "/update", map[string]string{"Origin": "http://" + host}, form)
	if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/" || starts != 0 {
		t.Errorf("code %d location %q starts %d", res.Code, res.Header().Get("Location"), starts)
	}
}

func TestUpdatingBannerNamesTheRunningVersion(t *testing.T) {
	var mu sync.Mutex
	version, ok := "0.3.0", true
	entered := make(chan struct{})
	release := make(chan struct{})
	h := updateHandler(t, &UpdateOptions{
		Available: func() (string, bool) { mu.Lock(); defer mu.Unlock(); return version, ok },
		Start:     func(string) error { close(entered); <-release; return nil },
	})
	host := "127.0.0.1:8765"
	form := updateForm(t, h, host)
	done := make(chan struct{})
	go func() {
		defer close(done)
		do(t, h, "POST", host, "/update", map[string]string{"Origin": "http://" + host}, form)
	}()
	<-entered
	page := func() string { return do(t, h, "GET", host, "/", nil, nil).Body.String() }
	mu.Lock()
	version = "0.4.0"
	mu.Unlock()
	if p := page(); !strings.Contains(p, "Updating to 0.3.0") || strings.Contains(p, "0.4.0") {
		t.Error("banner must name the running version, not the new offer")
	}
	mu.Lock()
	version, ok = "", false
	mu.Unlock()
	if !strings.Contains(page(), "Updating to 0.3.0") {
		t.Error("banner must stay while the install runs without an offer")
	}
	close(release)
	<-done
}

func TestUpdateErrorBannerFollowsOfferedVersion(t *testing.T) {
	var mu sync.Mutex
	version, ok := "0.3.0", true
	h := updateHandler(t, &UpdateOptions{
		Available: func() (string, bool) { mu.Lock(); defer mu.Unlock(); return version, ok },
		Start:     func(string) error { return errors.New("checksum mismatch") },
	})
	host := "127.0.0.1:8765"
	form := updateForm(t, h, host)
	do(t, h, "POST", host, "/update", map[string]string{"Origin": "http://" + host}, form)
	page := func() string { return do(t, h, "GET", host, "/", nil, nil).Body.String() }
	if !strings.Contains(page(), "Update failed:") {
		t.Fatal("banner expected for the offered version")
	}
	mu.Lock()
	version, ok = "", false
	mu.Unlock()
	if strings.Contains(page(), "Update failed:") {
		t.Error("banner must vanish when no update is offered")
	}
	mu.Lock()
	version, ok = "0.4.0", true
	mu.Unlock()
	if strings.Contains(page(), "Update failed:") {
		t.Error("banner must not carry over to another version")
	}
}
