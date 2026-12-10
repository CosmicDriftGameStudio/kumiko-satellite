// Package api is the HTTP client for the connectors endpoints of a Kumiko app.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/net/publicsuffix"
)

// ErrMovedToOtherSite is returned by Heartbeat when the app announced a move to
// a different registrable domain. Such a move is never followed automatically.
var ErrMovedToOtherSite = errors.New("app announced a move to another domain; pair this device again to follow it")

const (
	ClientID = "kumiko-satellite"
	// The guide names /connectors as the default mount point of the routes.
	mountPath = "/connectors"
)

// Endpoint turns the app URL into the connectors base URL. Plain http is only
// accepted for loopback so a token never travels unencrypted by accident.
func Endpoint(appURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(appURL))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid app URL %q", appURL)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", errors.New("app URL must not contain credentials, query or fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return "", errors.New("app URL must use https (http is only allowed for localhost)")
		}
	default:
		return "", errors.New("app URL must use https")
	}
	return strings.TrimRight(u.String(), "/") + mountPath, nil
}

// IsLoopbackHost reports whether host is localhost or a loopback address.
func IsLoopbackHost(host string) bool { return isLoopback(host) }

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Error is a non-success answer of the server.
type Error struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("server answered %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("server answered %d", e.Status)
}

// Quota reports that the tenant has no storage left; retrying does not help.
func (e *Error) Quota() bool {
	return e.Status == http.StatusInsufficientStorage || e.Code == "storage_quota_exceeded"
}

// Revoked reports that the token is no longer valid; the device must pair again.
func (e *Error) Revoked() bool {
	return e.Status == http.StatusUnauthorized || e.Code == "connector_revoked"
}

// Rejected reports a refusal of this very file that no retry will change.
func (e *Error) Rejected() bool {
	return e.Status == http.StatusUnprocessableEntity ||
		(e.Status == http.StatusRequestEntityTooLarge && !e.Quota())
}

func ErrorFromResponse(resp *http.Response) *Error {
	e := &Error{Status: resp.StatusCode}
	var body struct {
		Error string `json:"error"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if json.Unmarshal(raw, &body) == nil {
		e.Code = body.Error
	}
	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
		e.RetryAfter = time.Duration(secs) * time.Second
	}
	return e
}

// Client talks to an app with a device token.
type Client struct {
	token string
	http  *http.Client

	mu      sync.Mutex
	base    string
	onMoved func(newAppURL string)
}

func (c *Client) currentBase() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.base
}

// SetOnMoved registers the callback that learns the new app URL after the app
// announced a move by redirect.
func (c *Client) SetOnMoved(fn func(newAppURL string)) {
	c.mu.Lock()
	c.onMoved = fn
	c.mu.Unlock()
}

func New(appURL, token string) (*Client, error) {
	base, err := Endpoint(appURL)
	if err != nil {
		return nil, err
	}
	// No overall timeout cap below 15 minutes: a 50 MiB file may travel a slow line.
	// Redirects are never followed: the token must not travel to another host
	// unchecked. A move is only adopted through the heartbeat redirect, and only within the
	// same registrable domain.
	hc := &http.Client{
		Timeout:       15 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Client{base: base, token: token, http: hc}, nil
}

type Upload struct {
	Path        string // forward slashes, relative to the watched folder
	SHA256      string // lower-case hex
	Mtime       time.Time
	ContentType string
	Size        int64
	Body        io.Reader
}

func (c *Client) Upload(ctx context.Context, u Upload) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.currentBase()+"/v1/files", u.Body)
	if err != nil {
		return err
	}
	req.ContentLength = u.Size
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-Kumiko-Path", encodePath(u.Path))
	req.Header.Set("X-Kumiko-Sha256", u.SHA256)
	req.Header.Set("X-Kumiko-Mtime", u.Mtime.UTC().Format(time.RFC3339))
	if u.ContentType == "" {
		u.ContentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", u.ContentType)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	return ErrorFromResponse(resp)
}

func encodePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// SyncInfo is the optional sync block of the heartbeat.
type SyncInfo struct {
	State      string `json:"state"`
	Queued     int    `json:"queued"`
	Failed     int    `json:"failed"`
	LastError  string `json:"lastError,omitempty"`
	LastSyncAt string `json:"lastSyncAt,omitempty"`
}

// HeartbeatReply is the server's answer to a heartbeat. Name is the label the
// device is paired under; older servers omit it.
type HeartbeatReply struct {
	// Retry is true when the server asks for failed files to be tried again.
	Retry bool
	Name  string
}

const maxDeviceNameRunes = 120

// cleanDeviceName drops control characters and caps the length: the name is
// shown in the status window.
func cleanDeviceName(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > maxDeviceNameRunes {
		s = strings.TrimSpace(string(r[:maxDeviceNameRunes]))
	}
	return s
}

func (c *Client) postHeartbeat(ctx context.Context, base string, payload []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/heartbeat", strings.NewReader(string(payload)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	return c.http.Do(req)
}

// sameSite reports whether both hostnames (without port) belong to the same
// registrable domain. IPs and names without a public suffix only match
// themselves.
func sameSite(oldHost, newHost string) bool {
	if strings.EqualFold(oldHost, newHost) {
		return true
	}
	if net.ParseIP(oldHost) != nil || net.ParseIP(newHost) != nil {
		return false
	}
	oldSite, err := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(oldHost))
	if err != nil {
		return false
	}
	newSite, err := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(newHost))
	return err == nil && oldSite == newSite
}

// movedTo extracts the new app URL from a permanent redirect of the heartbeat.
// Only a Location that is the heartbeat route of another valid endpoint counts;
// anything else stays an ordinary error. A target on another registrable
// domain is refused with ErrMovedToOtherSite: it must never receive the token.
func (c *Client) movedTo(resp *http.Response) (newApp string, ok bool, err error) {
	if resp.StatusCode != http.StatusMovedPermanently && resp.StatusCode != http.StatusPermanentRedirect {
		return "", false, nil
	}
	loc, err := resp.Request.URL.Parse(resp.Header.Get("Location"))
	if err != nil || loc.RawQuery != "" || loc.Fragment != "" || loc.User != nil {
		return "", false, nil
	}
	const route = mountPath + "/v1/heartbeat"
	if !strings.HasSuffix(loc.Path, route) {
		return "", false, nil
	}
	app := *loc
	app.Path = strings.TrimSuffix(loc.Path, route)
	app.RawPath = ""
	newApp = strings.TrimRight(app.String(), "/")
	newBase, endpointErr := Endpoint(newApp)
	if endpointErr != nil || newBase == c.currentBase() {
		return "", false, nil
	}
	current, parseErr := url.Parse(c.currentBase())
	if parseErr != nil || !sameSite(current.Hostname(), loc.Hostname()) {
		return "", false, fmt.Errorf("%w: %s", ErrMovedToOtherSite, loc.Hostname())
	}
	return newApp, true, nil
}

// Heartbeat reports version and sync state.
func (c *Client) Heartbeat(ctx context.Context, version string, sync *SyncInfo) (HeartbeatReply, error) {
	if version == "" {
		version = "dev"
	}
	if len(version) > 64 {
		version = version[:64]
	}
	payload, err := json.Marshal(struct {
		Version string    `json:"version"`
		Sync    *SyncInfo `json:"sync,omitempty"`
	}{version, sync})
	if err != nil {
		return HeartbeatReply{}, err
	}
	resp, err := c.postHeartbeat(ctx, c.currentBase(), payload)
	if err != nil {
		return HeartbeatReply{}, err
	}
	newApp, moved, err := c.movedTo(resp)
	if err != nil {
		resp.Body.Close()
		return HeartbeatReply{}, err
	}
	if moved {
		resp.Body.Close()
		newBase, _ := Endpoint(newApp)
		// Adopt the address only once the new host confirmed it: a target that
		// is unreachable from this network must not be saved for good.
		if resp, err = c.postHeartbeat(ctx, newBase, payload); err != nil {
			return HeartbeatReply{}, err
		}
		if resp.StatusCode == http.StatusOK {
			c.mu.Lock()
			c.base = newBase
			fn := c.onMoved
			c.mu.Unlock()
			if fn != nil {
				fn(newApp)
			}
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return HeartbeatReply{}, ErrorFromResponse(resp)
	}
	var out struct {
		Retry bool   `json:"retry"`
		Name  string `json:"name"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out)
	return HeartbeatReply{Retry: out.Retry, Name: cleanDeviceName(out.Name)}, nil
}
