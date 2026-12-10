package federation

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A history manifest is signed as a detached Ed25519 signature over
// ManifestContext followed by its exact bytes, sent in the
// ManifestSignatureHeader as keyid="…", sig=:base64:.
const (
	ManifestSignatureHeader = "FreeBeamer-Manifest-Signature"
	ManifestContext         = "freebeamer-vehicle-history-v1\n"
)

var ErrManifestSignature = errors.New("federation: the history manifest's signature does not verify")

// ManifestHeader builds the header value from a stored signature.
func ManifestHeader(keyID string, sig []byte) string {
	return fmt.Sprintf(`keyid="%s", sig=:%s:`, keyID, base64.StdEncoding.EncodeToString(sig))
}

// ManifestSignature signs a manifest; the raw signature is stored with
// the transfer and sent with ManifestHeader.
func ManifestSignature(key ed25519.PrivateKey, manifest []byte) []byte {
	return ed25519.Sign(key, append([]byte(ManifestContext), manifest...))
}

// ManifestKeyID is the key a manifest signature header names.
func ManifestKeyID(header string) string {
	rawKey, _, _ := strings.Cut(header, ", ")
	id, err := strconv.Unquote(strings.TrimPrefix(rawKey, "keyid="))
	if err != nil {
		return ""
	}
	return id
}

// VerifyManifest checks header against the signer's pinned key.
func VerifyManifest(header string, keyID string, key ed25519.PublicKey, manifest []byte) error {
	rawKey, rawSig, ok := strings.Cut(header, ", ")
	if !ok {
		return ErrManifestSignature
	}
	gotKey, err := strconv.Unquote(strings.TrimPrefix(rawKey, "keyid="))
	if err != nil || !strings.HasPrefix(rawKey, "keyid=") || gotKey != keyID {
		return fmt.Errorf("%w: signed with key %q, pinned key is %q", ErrManifestSignature, gotKey, keyID)
	}
	b64, ok := strings.CutPrefix(rawSig, "sig=:")
	if !ok || !strings.HasSuffix(b64, ":") {
		return ErrManifestSignature
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(b64, ":"))
	if err != nil || !ed25519.Verify(key, append([]byte(ManifestContext), manifest...), sig) {
		return ErrManifestSignature
	}
	return nil
}
