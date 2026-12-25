// Package downloadkey issues and reads download keys (qits-5197): the key a
// request to a public host carries on a path that is not declared
// `access: open`, checked by the public entry (qits-public, the public
// ingress) before any service is asked.
//
// A key is
//
//	qk1.<kid>.<payload>.<sig>
//
// every part unpadded base64url (RFC 4648 §5):
//
//   - kid: the first 8 bytes of sha256 of the issuer's Ed25519 public key
//     (32 raw bytes), 11 characters;
//   - payload: the key id (16 random bytes) then the expiry (uint64 big
//     endian, Unix seconds), 24 bytes, 32 characters;
//   - sig: the Ed25519 signature (64 bytes, 86 characters) of
//     "qits-download-key/1\n" + kid + "." + payload, the two parts as they
//     appear in the key.
//
// A key is 135 characters; anything else is malformed. A key is valid at now
// when its kid names a key the issuer registered, the signature verifies with
// that key, now is before the expiry and the issuer has not ended its key id.
// The last check is the entry's: the issuer tells it over the registration
// session which key ids it ended (publicclaim, Options.Issuer).
//
// An issuer's join token carries the key: <prefix><key>~<secret>. FromToken
// reads it back; the key alone lets nobody join, because it lacks the secret.
package downloadkey

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"time"
)

// Prefix starts every key: the format's version.
const Prefix = "qk1."

// signContext is what the signature covers before the key's parts.
const signContext = "qits-download-key/1\n"

// The lengths of a key and its parts, in characters.
const (
	KeyLen     = len(Prefix) + kidLen + 1 + payloadLen + 1 + sigLen // 135
	IDTextLen  = 22
	kidLen     = 11
	payloadLen = 32
	sigLen     = 86
)

// ErrMalformed is every key that is not of the format's shape.
var ErrMalformed = errors.New("downloadkey: not a download key")

var b64 = base64.RawURLEncoding.Strict()

// Parsed is a key that is well-formed. Nothing in it is checked yet but its
// shape: Verify checks the signature, Live the expiry.
type Parsed struct {
	// KID names the issuer's public key (KID).
	KID string
	// ID is the key id; IDText(ID) is how an ended line names it.
	ID [16]byte
	// Expiry is the first instant the key is no longer valid.
	Expiry time.Time
	// Signed is the bytes the signature covers.
	Signed []byte
	// Signature is the Ed25519 signature, 64 bytes.
	Signature []byte
}

// NewID returns a random key id from crypto/rand.
func NewID() [16]byte {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		panic("downloadkey: crypto/rand: " + err.Error())
	}
	return id
}

// KID is the kid of a public key: base64url of the first 8 bytes of its
// sha256.
func KID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return b64.EncodeToString(sum[:8])
}

// IDText is a key id as an ended line names it: base64url, 22 characters.
func IDText(id [16]byte) string { return b64.EncodeToString(id[:]) }

// Issue signs a key for id that is valid until expiry (to the second, rounded
// down; an expiry before the epoch is the epoch).
func Issue(priv ed25519.PrivateKey, id [16]byte, expiry time.Time) string {
	kid := KID(priv.Public().(ed25519.PublicKey))
	var payload [24]byte
	copy(payload[:16], id[:])
	binary.BigEndian.PutUint64(payload[16:], uint64(max(expiry.Unix(), 0)))
	head := kid + "." + b64.EncodeToString(payload[:])
	sig := ed25519.Sign(priv, []byte(signContext+head))
	return Prefix + head + "." + b64.EncodeToString(sig)
}

// Parse reads a key's parts. It refuses, with ErrMalformed, a key of another
// length or shape: a part that is not canonical unpadded base64url of its
// length, or an expiry past what time.Unix holds.
func Parse(key string) (Parsed, error) {
	if len(key) != KeyLen || !strings.HasPrefix(key, Prefix) {
		return Parsed{}, ErrMalformed
	}
	parts := strings.Split(key[len(Prefix):], ".")
	if len(parts) != 3 || len(parts[0]) != kidLen || len(parts[1]) != payloadLen || len(parts[2]) != sigLen {
		return Parsed{}, ErrMalformed
	}
	for _, p := range parts {
		if !alphabet(p) {
			return Parsed{}, ErrMalformed
		}
	}
	kid, err := b64.DecodeString(parts[0])
	if err != nil || len(kid) != 8 {
		return Parsed{}, ErrMalformed
	}
	payload, err := b64.DecodeString(parts[1])
	if err != nil || len(payload) != 24 {
		return Parsed{}, ErrMalformed
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Parsed{}, ErrMalformed
	}
	exp := binary.BigEndian.Uint64(payload[16:])
	if exp > math.MaxInt64 {
		return Parsed{}, ErrMalformed
	}
	p := Parsed{KID: parts[0], Expiry: time.Unix(int64(exp), 0).UTC(), Signature: sig,
		Signed: []byte(signContext + parts[0] + "." + parts[1])}
	copy(p.ID[:], payload[:16])
	return p, nil
}

// alphabet reports whether s holds only base64url characters; the decoder
// alone would skip a newline.
func alphabet(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// Verify reports whether pub is the key the kid names and the signature
// verifies with it. It does not look at the expiry (Live).
func (p Parsed) Verify(pub ed25519.PublicKey) bool {
	if len(pub) != ed25519.PublicKeySize || len(p.Signature) != ed25519.SignatureSize || KID(pub) != p.KID {
		return false
	}
	return ed25519.Verify(pub, p.Signed, p.Signature)
}

// Live reports whether now is before the expiry: at the expiry the key is
// no longer valid.
func (p Parsed) Live(now time.Time) bool { return now.Before(p.Expiry) }

// FromToken reads the key out of a join token <prefix><key>~<secret>: the key
// is everything between prefix, which is the whole fixed part before it, and
// the first '~'. ok is false when the token does not start with prefix, has no
// '~', has an empty secret, or what stands there is not a well-formed key.
func FromToken(token, prefix string) (key string, ok bool) {
	rest, found := strings.CutPrefix(token, prefix)
	if !found {
		return "", false
	}
	key, secret, found := strings.Cut(rest, "~")
	if !found || secret == "" {
		return "", false
	}
	if _, err := Parse(key); err != nil {
		return "", false
	}
	return key, true
}
