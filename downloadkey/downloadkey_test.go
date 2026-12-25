package downloadkey

import (
	"crypto/ed25519"
	"strings"
	"testing"
	"time"
)

// The test vector of qits-5197: seed 0x00..0x1f, key id 0x10..0x1f, expiry
// 2100-01-01T00:00:00Z. qits-public-service and public-ingress-goservice
// assert the same literal; it was checked against openssl's Ed25519 too.
const vectorKey = "qk1.Vkdap1RjR0w.EBESExQVFhcYGRobHB0eHwAAAAD0hlcA.rQxUIeKSfWHnV5EdOndl3tPK56c-JHTjosP6_OrKCJaWSN26bNCamJEr9E_nBGXgIj3Lhb7uLhW1Yzzpe8Z2Bw"

var vectorExpiry = time.Unix(4102444800, 0)

func vector() (ed25519.PrivateKey, [16]byte) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	var id [16]byte
	for i := range id {
		id[i] = byte(0x10 + i)
	}
	return ed25519.NewKeyFromSeed(seed), id
}

func pub(priv ed25519.PrivateKey) ed25519.PublicKey { return priv.Public().(ed25519.PublicKey) }

func TestTheVector(t *testing.T) {
	priv, id := vector()
	key := Issue(priv, id, vectorExpiry)
	if key != vectorKey {
		t.Fatalf("the vector is\n%s\nnot\n%s", key, vectorKey)
	}
	if len(key) != 135 || KeyLen != 135 {
		t.Fatalf("length %d", len(key))
	}
	p, err := Parse(key)
	if err != nil {
		t.Fatal(err)
	}
	if p.KID != "Vkdap1RjR0w" || p.KID != KID(pub(priv)) || p.ID != id || !p.Expiry.Equal(vectorExpiry) {
		t.Fatalf("parsed %+v", p)
	}
	if IDText(p.ID) != "EBESExQVFhcYGRobHB0eHw" || len(IDText(p.ID)) != IDTextLen {
		t.Fatalf("id text %q", IDText(p.ID))
	}
	if string(p.Signed) != "qits-download-key/1\nVkdap1RjR0w.EBESExQVFhcYGRobHB0eHwAAAAD0hlcA" {
		t.Fatalf("signed %q", p.Signed)
	}
	if !p.Verify(pub(priv)) {
		t.Fatal("the vector does not verify")
	}
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	if !p.Live(now) || !p.Live(vectorExpiry.Add(-time.Second)) {
		t.Fatal("not live before the expiry")
	}
	if p.Live(vectorExpiry) || p.Live(vectorExpiry.Add(time.Nanosecond)) {
		t.Fatal("live at the expiry")
	}
}

// One changed character in each part, at each position, and the key fails:
// malformed, or a signature that does not verify.
func TestEveryChangedCharacterFails(t *testing.T) {
	priv, _ := vector()
	for i := len(Prefix); i < len(vectorKey); i++ {
		if vectorKey[i] == '.' {
			continue
		}
		for _, c := range []byte{'A', 'B', 'g', 'Q', '-', '_', 'w'} {
			if c == vectorKey[i] {
				continue
			}
			changed := vectorKey[:i] + string(c) + vectorKey[i+1:]
			if p, err := Parse(changed); err == nil && p.Verify(pub(priv)) {
				t.Fatalf("changed at %d to %c and still valid", i, c)
			}
		}
	}
}

func TestAnotherIssuersKeyDoesNotVerify(t *testing.T) {
	priv, id := vector()
	other := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	p, err := Parse(Issue(priv, id, vectorExpiry))
	if err != nil {
		t.Fatal(err)
	}
	if p.Verify(pub(other)) || p.Verify(nil) || p.Verify(pub(other)[:31]) {
		t.Fatal("verified with another key")
	}
	// The same signature under another issuer's kid fails too.
	forged := Prefix + KID(pub(other)) + vectorKey[len(Prefix)+kidLen:]
	if q, err := Parse(forged); err != nil || q.Verify(pub(priv)) || q.Verify(pub(other)) {
		t.Fatalf("forged kid: %v", err)
	}
}

func TestMalformedKeys(t *testing.T) {
	for name, key := range map[string]string{
		"empty":          "",
		"short":          vectorKey[:134],
		"long":           vectorKey + "A",
		"other version":  "qk2" + vectorKey[3:],
		"padding":        vectorKey[:134] + "=",
		"newline":        vectorKey[:20] + "\n" + vectorKey[21:],
		"plus":           vectorKey[:20] + "+" + vectorKey[21:],
		"slash":          vectorKey[:20] + "/" + vectorKey[21:],
		"dot moved":      vectorKey[:4+10] + "." + vectorKey[4+10:4+11] + vectorKey[4+12:],
		"no dots":        strings.ReplaceAll(vectorKey, ".", "A"),
		"non-canonical":  vectorKey[:134] + "x", // the spare low bits of the signature set
		"kid spare bits": vectorKey[:4+10] + "x" + vectorKey[4+11:],
	} {
		if _, err := Parse(key); err != ErrMalformed {
			t.Errorf("%s: %v", name, err)
		}
	}
	// An expiry past what time.Unix holds.
	payload := make([]byte, 24)
	payload[16] = 0x80
	big := Prefix + "Vkdap1RjR0w." + b64.EncodeToString(payload) + vectorKey[len(vectorKey)-87:]
	if _, err := Parse(big); err != ErrMalformed {
		t.Errorf("expiry past int64: %v", err)
	}
}

func TestIssueAndExpiry(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b := NewID(), NewID()
	if a == b || a == [16]byte{} {
		t.Fatal("NewID repeats")
	}
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	p, err := Parse(Issue(priv, a, exp.Add(500*time.Millisecond)))
	if err != nil || !p.Verify(pub(priv)) || p.ID != a || !p.Expiry.Equal(exp) {
		t.Fatalf("%+v %v", p, err)
	}
	if q, err := Parse(Issue(priv, a, time.Unix(-5, 0))); err != nil || !q.Expiry.Equal(time.Unix(0, 0)) || q.Live(time.Now()) {
		t.Fatalf("before the epoch: %+v %v", q, err)
	}
}

func TestFromToken(t *testing.T) {
	const prefix = "qits_onb_k7_"
	for _, tc := range []struct {
		token string
		ok    bool
	}{
		{prefix + vectorKey + "~s3cr3t", true},
		{prefix + vectorKey + "~s~t", true},
		{prefix + vectorKey + "~", false},
		{prefix + vectorKey, false},
		{"qits_onb_k8_" + vectorKey + "~s", false},
		{prefix + vectorKey[:134] + "~s", false},
		{prefix + "x" + vectorKey + "~s", false},
		{"", false},
	} {
		key, ok := FromToken(tc.token, prefix)
		if ok != tc.ok || (ok && key != vectorKey) || (!ok && key != "") {
			t.Errorf("token #%d: %q %v", len(tc.token), key, ok)
		}
	}
}
