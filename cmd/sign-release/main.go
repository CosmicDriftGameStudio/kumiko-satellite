// Command sign-release writes <file>.sig next to every release asset given on
// the command line: a base64 ed25519 signature over update.SignedMessage. The
// key comes only from the environment so it never lands in a file or the log.
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/CosmicDriftGameStudio/kumiko-satellite/internal/update"
)

const keyEnv = "SATELLITE_UPDATE_SIGNING_KEY"

func main() {
	if err := run(os.Args[1:], os.Getenv(keyEnv), update.ReleaseKey()); err != nil {
		fmt.Fprintln(os.Stderr, "sign-release:", err)
		os.Exit(1)
	}
}

// parseKey accepts the base64 of a 32-byte seed.
func parseKey(b64 string) (ed25519.PrivateKey, error) {
	if strings.TrimSpace(b64) == "" {
		return nil, errors.New(keyEnv + " is not set")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("%s is not base64", keyEnv)
	}
	if len(raw) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s has the wrong length", keyEnv)
	}
	return ed25519.NewKeyFromSeed(raw), nil
}

// run signs only if builtIn (the key compiled into the satellites) is set and
// is the public half of the signing key; otherwise the installed satellites
// would reject every update.
func run(args []string, keyB64 string, builtIn ed25519.PublicKey) error {
	if len(args) < 2 {
		return errors.New("usage: sign-release <version> <asset>...")
	}
	key, err := parseKey(keyB64)
	if err != nil {
		return err
	}
	if len(builtIn) != ed25519.PublicKeySize {
		return errors.New("no update public key is built in (internal/update/pubkey.go); every satellite would reject the signed release")
	}
	if !builtIn.Equal(key.Public()) {
		return fmt.Errorf("%s does not match the public key built into the satellite (internal/update/pubkey.go)", keyEnv)
	}
	version := strings.TrimPrefix(args[0], "v")
	for _, path := range args[1:] {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		msg := update.SignedMessage(version, filepath.Base(path), hex.EncodeToString(sum[:]))
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(key, msg))
		if err := os.WriteFile(path+".sig", []byte(sig+"\n"), 0o644); err != nil {
			return err
		}
	}
	return nil
}
