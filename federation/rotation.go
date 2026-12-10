package federation

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
)

// Rotating a server key: the old key endorses the new one, and the garage
// service publishes the endorsement in /.well-known/freebeamer. A peer
// that pinned the old key follows a chain of endorsements from it to the
// new key on its own. A key change without one (a lost or stolen key)
// still waits for a manager to accept it.

const endorsementContext = "freebeamer-key-endorsement-v1\n"

// Endorsement says: the holder of key By vouches for key KeyID.
type Endorsement struct {
	KeyID     string `json:"key_id"`
	PublicKey string `json:"ed25519_public_key"`
	By        string `json:"by"`
	Signature string `json:"signature"`
}

func endorsementMessage(keyID, pubB64 string) []byte {
	return []byte(endorsementContext + keyID + "\n" + pubB64)
}

// Endorse has old vouch for next.
func Endorse(old ed25519.PrivateKey, next ed25519.PublicKey) Endorsement {
	e := Endorsement{KeyID: KeyID(next), PublicKey: base64.StdEncoding.EncodeToString(next), By: KeyID(old.Public().(ed25519.PublicKey))}
	e.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(old, endorsementMessage(e.KeyID, e.PublicKey)))
	return e
}

// verify checks e was signed by the key by, and returns the endorsed key.
func (e Endorsement) verify(by ed25519.PublicKey) (ed25519.PublicKey, bool) {
	pub, err := base64.StdEncoding.DecodeString(e.PublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize || KeyID(pub) != e.KeyID || e.By != KeyID(by) {
		return nil, false
	}
	sig, err := base64.StdEncoding.DecodeString(e.Signature)
	if err != nil || !ed25519.Verify(by, endorsementMessage(e.KeyID, e.PublicKey), sig) {
		return nil, false
	}
	return pub, true
}

// String is the compact form operators pass to the garage service:
// key_id:public_key:by:signature.
func (e Endorsement) String() string {
	return strings.Join([]string{e.KeyID, e.PublicKey, e.By, e.Signature}, ":")
}

func ParseEndorsement(s string) (Endorsement, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 4 {
		return Endorsement{}, errors.New("federation: an endorsement is key_id:public_key:by:signature")
	}
	return Endorsement{KeyID: parts[0], PublicKey: parts[1], By: parts[2], Signature: parts[3]}, nil
}

// maxRotations bounds how many endorsements a peer follows.
const maxRotations = 16

// Rotated follows endorsements from the pinned key to the key named
// target, each signed by the one before. It returns target's key if the
// chain holds.
func (id Identity) Rotated(pinnedID string, pinned ed25519.PublicKey, target string) (ed25519.PublicKey, bool) {
	curID, cur := pinnedID, pinned
	for range maxRotations {
		if curID == target {
			return cur, curID != pinnedID
		}
		advanced := false
		for _, e := range id.Endorsements {
			if e.By != curID {
				continue
			}
			if next, ok := e.verify(cur); ok {
				curID, cur, advanced = e.KeyID, next, true
				break
			}
		}
		if !advanced {
			return nil, false
		}
	}
	return nil, false
}
