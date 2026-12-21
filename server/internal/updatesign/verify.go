// Package updatesign verifies Ed25519 signatures used by the app update
// manifest and plugin market index, matching the Python v0.54 implementation.
package updatesign

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Verify checks a standard-base64 Ed25519 signature over raw. pubkeyB64 is the
// standard-base64 encoding of the 32-byte raw public key.
func Verify(raw, sigText []byte, pubkeyB64 string) error {
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubkeyB64))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("invalid ed25519 public key")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigText)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("invalid ed25519 signature encoding")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), raw, sig) {
		return fmt.Errorf("invalid ed25519 signature")
	}
	return nil
}
