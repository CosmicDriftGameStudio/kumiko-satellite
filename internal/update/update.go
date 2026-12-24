// Package update looks for a newer GitHub release and swaps the running
// executable for it after checking the SHA-256 the release publishes and an
// ed25519 signature over version, asset name and that SHA-256.
package update

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	LatestURL      = "https://api.github.com/repos/CosmicDriftGameStudio/kumiko-satellite/releases/latest"
	DownloadPrefix = "https://github.com/CosmicDriftGameStudio/kumiko-satellite/releases/download/"
	maxBinaryBytes = 64 << 20
	maxJSONBytes   = 1 << 20
	maxSigBytes    = 1 << 10
)

// Release is the newer version with what is needed to install it.
type Release struct {
	Version      string // without leading v
	PageURL      string
	AssetName    string
	AssetURL     string // empty on macOS: the app bundle is installed by hand
	SHA256       string // hex
	SignatureURL string // base64 ed25519 signature, see SignedMessage
}

// Checker talks to the release API. The zero value uses the fixed GitHub
// URLs, the embedded public key and the running platform; the fields exist
// for tests.
type Checker struct {
	BaseURL        string
	DownloadPrefix string
	Client         *http.Client
	GOOS, GOARCH   string
	PublicKey      ed25519.PublicKey
}

func (c Checker) publicKey() ed25519.PublicKey {
	if c.PublicKey != nil {
		return c.PublicKey
	}
	return releaseKey
}

// SignedMessage is what the release signature covers. Version and asset name
// bind it to one release and platform, so an old or other signed file cannot
// be replayed as an update.
func SignedMessage(version, assetName, sha256Hex string) []byte {
	return []byte("kumiko-satellite-update/v1\n" + version + "\n" + assetName + "\n" + sha256Hex)
}

func (c Checker) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (c Checker) target() (string, string) {
	goos, goarch := c.GOOS, c.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
}

// AssetName is the release asset of a platform (macOS ships an .app.zip instead).
func AssetName(goos, goarch string) string {
	name := "kumiko-satellite-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

type apiRelease struct {
	TagName string     `json:"tag_name"`
	HTMLURL string     `json:"html_url"`
	Assets  []apiAsset `json:"assets"`
}

type apiAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
}

// Check reports the latest release and whether it is newer than current.
// "dev" and unparsable versions never update.
func (c Checker) Check(ctx context.Context, current string) (Release, bool, error) {
	cur, ok := parseVersion(current)
	if !ok {
		return Release{}, false, nil
	}
	base := c.BaseURL
	if base == "" {
		base = LatestURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil {
		return Release{}, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.client().Do(req)
	if err != nil {
		return Release{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Release{}, false, fmt.Errorf("release check: HTTP %d", resp.StatusCode)
	}
	var api apiRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBytes)).Decode(&api); err != nil {
		return Release{}, false, fmt.Errorf("release check: %w", err)
	}
	latest, ok := parseVersion(api.TagName)
	if !ok || !newer(latest, cur) {
		return Release{}, false, nil
	}
	rel := Release{Version: strings.TrimPrefix(api.TagName, "v"), PageURL: api.HTMLURL}
	goos, goarch := c.target()
	if goos == "darwin" {
		return rel, true, nil
	}
	want := AssetName(goos, goarch)
	prefix := c.DownloadPrefix
	if prefix == "" {
		prefix = DownloadPrefix
	}
	var asset, sig *apiAsset
	for i := range api.Assets {
		switch api.Assets[i].Name {
		case want:
			asset = &api.Assets[i]
		case want + ".sig":
			sig = &api.Assets[i]
		}
	}
	if asset == nil {
		return Release{}, false, fmt.Errorf("release %s has no asset %s", rel.Version, want)
	}
	urls := []string{asset.URL}
	if sig != nil {
		urls = append(urls, sig.URL)
	}
	for _, a := range urls {
		if !strings.HasPrefix(a, prefix) {
			return Release{}, false, fmt.Errorf("release asset %s has an unexpected download URL", want)
		}
	}
	hexSum, ok := strings.CutPrefix(asset.Digest, "sha256:")
	if raw, err := hex.DecodeString(hexSum); !ok || err != nil || len(raw) != sha256.Size {
		return Release{}, false, fmt.Errorf("release asset %s has no sha256 digest", want)
	}
	rel.AssetName, rel.AssetURL, rel.SHA256 = want, asset.URL, strings.ToLower(hexSum)
	// A missing .sig still reports the release (the headless mode only links
	// it); Apply refuses without a SignatureURL.
	if sig != nil {
		rel.SignatureURL = sig.URL
	}
	return rel, true, nil
}

type version [3]int

func parseVersion(s string) (version, bool) {
	var v version
	parts := strings.Split(strings.TrimPrefix(s, "v"), ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func newer(a, b version) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// Apply downloads the asset next to exePath, checks its digest and signature
// and swaps it in; the old file stays as <exe>.old until CleanupOld.
func (c Checker) Apply(ctx context.Context, rel Release, exePath string) error {
	if rel.AssetURL == "" {
		return errors.New("this release has no installable file for this platform")
	}
	if rel.SignatureURL == "" {
		return errors.New("this release has no signature for this platform, so it cannot be verified")
	}
	key := c.publicKey()
	if key == nil {
		return errors.New("this build has no update signing key, so it cannot verify updates")
	}
	prefix := c.DownloadPrefix
	if prefix == "" {
		prefix = DownloadPrefix
	}
	if !strings.HasPrefix(rel.AssetURL, prefix) || !strings.HasPrefix(rel.SignatureURL, prefix) {
		return errors.New("unexpected download URL")
	}
	newPath, oldPath := exePath+".new", exePath+".old"
	if err := c.download(ctx, rel, newPath); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err := c.verifySignature(ctx, rel, key); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	goos, _ := c.target()
	if goos != "windows" {
		// The update keeps the access rights the installed file has instead of opening it to everyone.
		installed, err := os.Stat(exePath)
		if err == nil {
			err = os.Chmod(newPath, installed.Mode().Perm())
		}
		if err != nil {
			_ = os.Remove(newPath)
			return err
		}
	}
	_ = os.Remove(oldPath)
	if err := os.Rename(exePath, oldPath); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err := os.Rename(newPath, exePath); err != nil {
		_ = os.Rename(oldPath, exePath)
		_ = os.Remove(newPath)
		return err
	}
	return nil
}

// verifySignature runs after the digest check, so the signed SHA-256 is the
// one of the file on disk.
func (c Checker) verifySignature(ctx context.Context, rel Release, key ed25519.PublicKey) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.SignatureURL, nil)
	if err != nil {
		return err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("signature download: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSigBytes+1))
	if err != nil {
		return err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(body)))
	if len(body) > maxSigBytes || err != nil || len(raw) != ed25519.SignatureSize {
		return errors.New("update signature is malformed")
	}
	if !ed25519.Verify(key, SignedMessage(rel.Version, rel.AssetName, rel.SHA256), raw) {
		return errors.New("update signature does not match")
	}
	return nil
}

func (c Checker) download(ctx context.Context, rel Release, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.AssetURL, nil)
	if err != nil {
		return err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxBinaryBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > maxBinaryBytes {
		return errors.New("download is larger than the allowed size")
	}
	if hex.EncodeToString(h.Sum(nil)) != rel.SHA256 {
		return errors.New("download does not match the published checksum")
	}
	return nil
}

// CleanupOld removes the file left by the previous update; on Windows it may
// still be locked, then the next start removes it.
func CleanupOld(exePath string) {
	_ = os.Remove(exePath + ".old")
}
