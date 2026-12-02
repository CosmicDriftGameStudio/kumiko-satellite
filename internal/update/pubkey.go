package update

import (
	"crypto/ed25519"
	"encoding/base64"
)

// publicKeyBase64 is the base64 ed25519 public key whose private half signs
// the release assets (secret SATELLITE_UPDATE_SIGNING_KEY in CI). While it is
// empty no update can be installed and sign-release refuses to sign.
const publicKeyBase64 = "tOXq8eS1oJoE4kLBTm+cS4NGJ0WJvM/s9dbc5WhW29Y="

// A var so a test can run the unconfigured case whatever key is compiled in.
var releaseKey = decodePublicKey(publicKeyBase64)

// ReleaseKey is the compiled-in update key; nil while none is configured.
func ReleaseKey() ed25519.PublicKey { return releaseKey }

// A malformed value also yields nil; TestCompiledPublicKeyDecodes keeps that
// from passing as "not configured".
func decodePublicKey(b64 string) ed25519.PublicKey {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(raw)
}
