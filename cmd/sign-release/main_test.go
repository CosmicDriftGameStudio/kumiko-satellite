package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/update"
)

func TestRunWritesSignatureTheUpdaterAccepts(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	asset := filepath.Join(t.TempDir(), "kumiko-satellite-linux-amd64")
	if err := os.WriteFile(asset, []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"v0.3.0", asset}, base64.StdEncoding.EncodeToString(priv.Seed()), pub); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(asset + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("binary"))
	msg := update.SignedMessage("0.3.0", "kumiko-satellite-linux-amd64", hex.EncodeToString(sum[:]))
	if !ed25519.Verify(pub, msg, sig) {
		t.Error("signature does not verify")
	}
}

func TestRunWithoutKeyAborts(t *testing.T) {
	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	asset := filepath.Join(t.TempDir(), "kumiko-satellite-linux-amd64")
	if err := os.WriteFile(asset, []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", "  ", "not base64!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if err := run([]string{"v0.3.0", asset}, key, otherPub); err == nil {
			t.Errorf("key %q must abort", key)
		}
		if _, err := os.Stat(asset + ".sig"); !os.IsNotExist(err) {
			t.Fatal("no .sig without a valid key")
		}
	}
}

func TestRunChecksTheBuiltInPublicKey(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	foreign, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	seed := base64.StdEncoding.EncodeToString(priv.Seed())
	for name, tc := range map[string]struct {
		builtIn ed25519.PublicKey
		ok      bool
	}{"empty": {nil, false}, "foreign": {foreign, false}, "matching": {pub, true}} {
		asset := filepath.Join(t.TempDir(), "kumiko-satellite-linux-amd64")
		if err := os.WriteFile(asset, []byte("binary"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := run([]string{"v0.3.0", asset}, seed, tc.builtIn)
		_, statErr := os.Stat(asset + ".sig")
		if tc.ok != (err == nil) || tc.ok != (statErr == nil) {
			t.Errorf("%s: err=%v sig written=%v", name, err, statErr == nil)
		}
	}
}
