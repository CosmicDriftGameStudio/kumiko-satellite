package update

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const newBinary = "new-binary-content"

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

const linuxAsset = "kumiko-satellite-linux-amd64"

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func signB64(key ed25519.PrivateKey, version, asset, sha string) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, SignedMessage(version, asset, sha)))
}

// fixture serves a release API, the asset and a valid signature for it;
// the checker trusts the key that signed.
func fixture(t *testing.T, tag, digest string) (Checker, *httptest.Server) {
	t.Helper()
	pub, priv := newKey(t)
	c, srv := fixtureSigned(t, tag, digest, func() (string, bool) {
		return signB64(priv, strings.TrimPrefix(tag, "v"), linuxAsset, sum(newBinary)), true
	})
	c.PublicKey = pub
	return c, srv
}

// fixtureSigned serves whatever signature body sig returns; present=false leaves out the .sig asset.
func fixtureSigned(t *testing.T, tag, digest string, sig func() (body string, present bool)) (Checker, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		sigAsset := ""
		if _, present := sig(); present {
			sigAsset = fmt.Sprintf(`,{"name":%q,"browser_download_url":%q,"digest":""}`, linuxAsset+".sig", srv.URL+"/dl/"+linuxAsset+".sig")
		}
		fmt.Fprintf(w, `{"tag_name":%q,"html_url":"https://example.test/rel","assets":[`+
			`{"name":%q,"browser_download_url":%q,"digest":%q}%s]}`,
			tag, linuxAsset, srv.URL+"/dl/"+linuxAsset, digest, sigAsset)
	})
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sig") {
			body, _ := sig()
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte(newBinary))
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return Checker{BaseURL: srv.URL + "/latest", DownloadPrefix: srv.URL + "/dl/", GOOS: "linux", GOARCH: "amd64"}, srv
}

func TestCheckVersions(t *testing.T) {
	for _, tc := range []struct {
		tag, current string
		want         bool
	}{
		{"v0.3.0", "0.2.1", true},
		{"v0.2.10", "0.2.9", true},
		{"v0.2.1", "0.2.1", false},
		{"v0.2.0", "0.2.1", false},
		{"v0.3.0", "dev", false},
		{"v0.3.0", "garbage", false},
		{"nightly", "0.2.1", false},
	} {
		c, _ := fixture(t, tc.tag, "sha256:"+sum(newBinary))
		rel, ok, err := c.Check(context.Background(), tc.current)
		if err != nil || ok != tc.want {
			t.Errorf("%s vs %s: ok=%v err=%v", tc.tag, tc.current, ok, err)
		}
		if ok && (rel.Version != "0.3.0" && rel.Version != "0.2.10" || rel.SHA256 != sum(newBinary) || rel.PageURL == "") {
			t.Errorf("release incomplete: %+v", rel)
		}
	}
}

func TestCheckRejectsBadDigestAndForeignURL(t *testing.T) {
	for _, digest := range []string{"", "md5:abcd", "sha256:zz", "sha256:abcd"} {
		c, _ := fixture(t, "v0.3.0", digest)
		if _, ok, err := c.Check(context.Background(), "0.2.1"); err == nil || ok {
			t.Errorf("digest %q must fail, ok=%v err=%v", digest, ok, err)
		}
	}
	c, _ := fixture(t, "v0.3.0", "sha256:"+sum(newBinary))
	c.DownloadPrefix = "https://github.com/CosmicDriftGameStudio/kumiko-satellite/releases/download/"
	if _, ok, err := c.Check(context.Background(), "0.2.1"); err == nil || ok {
		t.Errorf("foreign URL prefix must fail, ok=%v err=%v", ok, err)
	}
}

func TestAssetNameAndMac(t *testing.T) {
	if AssetName("windows", "amd64") != "kumiko-satellite-windows-amd64.exe" || AssetName("linux", "arm64") != "kumiko-satellite-linux-arm64" {
		t.Error("asset names")
	}
	c, _ := fixture(t, "v0.3.0", "")
	c.GOOS = "darwin"
	rel, ok, err := c.Check(context.Background(), "0.2.1")
	if err != nil || !ok || rel.AssetURL != "" || rel.PageURL == "" {
		t.Errorf("darwin only links the release page: %+v %v %v", rel, ok, err)
	}
}

func TestApplySwapsAndCleans(t *testing.T) {
	c, _ := fixture(t, "v0.3.0", "sha256:"+sum(newBinary))
	rel, ok, err := c.Check(context.Background(), "0.2.1")
	if err != nil || !ok {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "kumiko-satellite")
	mustWrite(t, exe, "old-binary")
	if err := os.Chmod(exe, 0o750); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, exe+".old", "stale")
	if err := c.Apply(context.Background(), rel, exe); err != nil {
		t.Fatal(err)
	}
	if got := read(t, exe); got != newBinary {
		t.Errorf("exe = %q", got)
	}
	if read(t, exe+".old") != "old-binary" {
		t.Error("previous exe must stay as .old")
	}
	if info, _ := os.Stat(exe); runtime.GOOS != "windows" && info.Mode().Perm() != 0o750 {
		t.Errorf("mode = %v, the update must keep 0750", info.Mode().Perm())
	}
	if _, err := os.Stat(exe + ".new"); !os.IsNotExist(err) {
		t.Error(".new must be gone")
	}
	CleanupOld(exe)
	if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
		t.Error("CleanupOld keeps .old")
	}
	CleanupOld(exe)
}

func TestApplyWrongDigestKeepsOldFile(t *testing.T) {
	c, _ := fixture(t, "v0.3.0", "sha256:"+sum("something else"))
	rel, ok, err := c.Check(context.Background(), "0.2.1")
	if err != nil || !ok {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "kumiko-satellite")
	mustWrite(t, exe, "old-binary")
	err = c.Apply(context.Background(), rel, exe)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("want checksum error, got %v", err)
	}
	if read(t, exe) != "old-binary" {
		t.Error("exe must be untouched")
	}
	for _, p := range []string{exe + ".new", exe + ".old"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s must not exist", p)
		}
	}
}

func TestApplyRefusesForeignURL(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "kumiko-satellite")
	mustWrite(t, exe, "old-binary")
	pub, _ := newKey(t)
	err := Checker{PublicKey: pub}.Apply(context.Background(), Release{AssetURL: "https://evil.example/x", SignatureURL: "https://evil.example/x.sig", SHA256: sum("x")}, exe)
	if err == nil || !strings.Contains(err.Error(), "unexpected download URL") || read(t, exe) != "old-binary" {
		t.Errorf("err=%v", err)
	}
}

func TestMissingSignatureAssetIsReportedButNotInstallable(t *testing.T) {
	c, _ := fixtureSigned(t, "v0.3.0", "sha256:"+sum(newBinary), func() (string, bool) { return "", false })
	rel, ok, err := c.Check(context.Background(), "0.2.1")
	if err != nil || !ok || rel.SignatureURL != "" {
		t.Fatalf("missing .sig still offers the release: ok=%v err=%v rel=%+v", ok, err, rel)
	}
	pub, _ := newKey(t)
	c.PublicKey = pub
	exe := filepath.Join(t.TempDir(), "kumiko-satellite")
	mustWrite(t, exe, "old-binary")
	if err := c.Apply(context.Background(), rel, exe); err == nil || !strings.Contains(err.Error(), "signature") || read(t, exe) != "old-binary" {
		t.Errorf("Apply must refuse without a signature: %v", err)
	}
}

func TestCompiledPublicKeyDecodes(t *testing.T) {
	if publicKeyBase64 != "" && decodePublicKey(publicKeyBase64) == nil {
		t.Fatal("publicKeyBase64 is set but not a base64 ed25519 public key")
	}
}

func TestApplyRejectsBadSignatures(t *testing.T) {
	_, otherKey := newKey(t)
	_, ownKey := newKey(t)
	for name, tc := range map[string]struct {
		sig  func(own ed25519.PrivateKey) string
		want string
	}{
		"foreign key":   {func(own ed25519.PrivateKey) string { return signB64(otherKey, "0.3.0", linuxAsset, sum(newBinary)) }, "does not match"},
		"other version": {func(own ed25519.PrivateKey) string { return signB64(own, "0.2.9", linuxAsset, sum(newBinary)) }, "does not match"},
		"other asset": {func(own ed25519.PrivateKey) string {
			return signB64(own, "0.3.0", "kumiko-satellite-linux-arm64", sum(newBinary))
		}, "does not match"},
		"other file":      {func(own ed25519.PrivateKey) string { return signB64(own, "0.3.0", linuxAsset, sum("something else")) }, "does not match"},
		"not base64":      {func(own ed25519.PrivateKey) string { return "!!!" }, "malformed"},
		"too short":       {func(own ed25519.PrivateKey) string { return base64.StdEncoding.EncodeToString([]byte("short")) }, "malformed"},
		"empty signature": {func(own ed25519.PrivateKey) string { return "" }, "malformed"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := fixtureSigned(t, "v0.3.0", "sha256:"+sum(newBinary), func() (string, bool) { return tc.sig(ownKey), true })
			c.PublicKey = ownKey.Public().(ed25519.PublicKey)
			rel, ok, err := c.Check(context.Background(), "0.2.1")
			if err != nil || !ok {
				t.Fatal(err)
			}
			exe := filepath.Join(t.TempDir(), "kumiko-satellite")
			mustWrite(t, exe, "old-binary")
			err = c.Apply(context.Background(), rel, exe)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q error, got %v", tc.want, err)
			}
			if read(t, exe) != "old-binary" {
				t.Error("exe must be untouched")
			}
			for _, p := range []string{exe + ".new", exe + ".old"} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Errorf("%s must not exist", p)
				}
			}
		})
	}
}

func TestApplyWithoutPublicKeyFailsClosed(t *testing.T) {
	c, _ := fixture(t, "v0.3.0", "sha256:"+sum(newBinary))
	rel, ok, err := c.Check(context.Background(), "0.2.1")
	if err != nil || !ok {
		t.Fatal(err)
	}
	c.PublicKey = nil
	saved := releaseKey
	releaseKey = nil
	t.Cleanup(func() { releaseKey = saved })
	exe := filepath.Join(t.TempDir(), "kumiko-satellite")
	mustWrite(t, exe, "old-binary")
	if err := c.Apply(context.Background(), rel, exe); err == nil || !strings.Contains(err.Error(), "signing key") {
		t.Fatalf("want signing key error, got %v", err)
	}
	if read(t, exe) != "old-binary" {
		t.Error("exe must be untouched")
	}
}

func mustWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
