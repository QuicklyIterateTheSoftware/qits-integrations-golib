// Package ids mints the platform's new ids: RFC 9562 version 7 UUIDs.
//
// A v7 id starts with its creation millisecond, so later ids sort later, and a
// B-tree index appends instead of scattering inserts. This is the Go side of
// qits-id-core's Ids.newId (qits-2910), with the same layout:
//
//	0-47   unix_ts_ms  milliseconds since the epoch
//	48-51  ver         0111
//	52-63  rand_a      a counter within the millisecond (RFC 9562 §6.2, method 1)
//	64-65  var         10
//	66-127 rand_b      62 random bits, new for every id
//
// Ids from one process are monotonic: on a new millisecond the counter starts
// at a random value in 0..0x7FF; in the same millisecond, or when the clock
// steps back, it counts up. A counter past 0xFFF moves the timestamp one
// millisecond ahead of the clock. Across processes the order is only as good
// as the clocks.
package ids

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// UUID is a 16-byte RFC 9562 UUID.
type UUID [16]byte

const (
	counterMax       = 0xFFF
	counterSeedBound = 0x800
)

// Generator mints v7 ids from a clock and a random source. The zero value is
// not usable; use New for the shared generator.
type Generator struct {
	mu      sync.Mutex
	now     func() int64
	random  func([]byte)
	lastMs  int64
	counter int
	started bool
}

func newGenerator(now func() int64, random func([]byte)) *Generator {
	return &Generator{now: now, random: random}
}

var shared = newGenerator(
	func() int64 { return time.Now().UnixMilli() },
	func(b []byte) {
		// crypto/rand.Read never returns an error on supported platforms (Go 1.24+).
		_, _ = rand.Read(b)
	},
)

// New returns a new version 7 UUID, monotonic within this process.
func New() UUID { return shared.Next() }

// Next returns the generator's next id.
func (g *Generator) Next() UUID {
	now := g.now()
	var seed [2]byte
	var randB [8]byte
	g.random(randB[:])

	g.mu.Lock()
	switch {
	case !g.started || now > g.lastMs:
		g.started = true
		g.lastMs = now
		g.random(seed[:])
		g.counter = int(binary.BigEndian.Uint16(seed[:])) % counterSeedBound
	default:
		g.counter++
		if g.counter > counterMax {
			g.lastMs++
			g.random(seed[:])
			g.counter = int(binary.BigEndian.Uint16(seed[:])) % counterSeedBound
		}
	}
	ms, count := g.lastMs, g.counter
	g.mu.Unlock()

	var u UUID
	msb := (uint64(ms)&0xFFFF_FFFF_FFFF)<<16 | 0x7000 | uint64(count)
	lsb := binary.BigEndian.Uint64(randB[:])&0x3FFF_FFFF_FFFF_FFFF | 0x8000_0000_0000_0000
	binary.BigEndian.PutUint64(u[:8], msb)
	binary.BigEndian.PutUint64(u[8:], lsb)
	return u
}

// String returns the canonical 8-4-4-4-12 lowercase form.
func (u UUID) String() string {
	var b [36]byte
	hex.Encode(b[0:8], u[0:4])
	b[8] = '-'
	hex.Encode(b[9:13], u[4:6])
	b[13] = '-'
	hex.Encode(b[14:18], u[6:8])
	b[18] = '-'
	hex.Encode(b[19:23], u[8:10])
	b[23] = '-'
	hex.Encode(b[24:], u[10:])
	return string(b[:])
}

// Version returns the UUID's version nibble.
func (u UUID) Version() int { return int(u[6] >> 4) }

// Time returns the creation time of a version 7 id, to the millisecond.
func (u UUID) Time() time.Time {
	ms := int64(binary.BigEndian.Uint64(u[:8]) >> 16)
	return time.UnixMilli(ms)
}

// MarshalText makes a UUID encode as its canonical string in JSON.
func (u UUID) MarshalText() ([]byte, error) { return []byte(u.String()), nil }

// UnmarshalText parses the canonical string form.
func (u *UUID) UnmarshalText(text []byte) error {
	parsed, err := Parse(string(text))
	if err != nil {
		return err
	}
	*u = parsed
	return nil
}

// ErrSyntax is returned by Parse for a string that is not a canonical UUID.
var ErrSyntax = errors.New("ids: not a canonical UUID")

// Parse reads the canonical 8-4-4-4-12 form, in either case. It accepts any
// version, so it also reads the platform's older v4 ids.
func Parse(s string) (UUID, error) {
	var u UUID
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return u, ErrSyntax
	}
	var compact [32]byte
	copy(compact[0:8], s[0:8])
	copy(compact[8:12], s[9:13])
	copy(compact[12:16], s[14:18])
	copy(compact[16:20], s[19:23])
	copy(compact[20:32], s[24:36])
	if _, err := hex.Decode(u[:], compact[:]); err != nil {
		return UUID{}, ErrSyntax
	}
	return u, nil
}
