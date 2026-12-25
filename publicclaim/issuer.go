package publicclaim

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// An issuer signs download keys (qits-5197): the key a request carries on a
// path of the public host that is not declared `access: open`. The entry
// learns the issuer's public keys, and which key ids it ended, over the
// registration session, in two control lines the service sends:
//
//	{"op":"ended","ended":[{"id":"<22-char key id>","until":<unix seconds>}, ...]}
//	{"op":"issuer-keys","keys":["<base64url 32-byte Ed25519 public key>", ...]}
//
// On each session, after the granted claim, the client sends the whole ended
// backlog first (chunks of MaxEndedPerLine, possibly none) and issuer-keys
// last, so an entry that restarted knows every ended key before any key of the
// issuer verifies (desk ruling 2026-12-25). Then each key id the service ends
// goes to every open session as it ends.

// The bounds of the issuer lines, as the entries enforce them: a line past
// them is a strike.
const (
	MaxIssuerKeys   = 4
	MaxEndedPerLine = 256
	// maxPendingEnded bounds what waits for one session; past it the session
	// sends the whole backlog again instead (the entry keeps 4096).
	maxPendingEnded = 4096
	// endedCallTimeout bounds one call of Issuer.Ended.
	endedCallTimeout = 30 * time.Second
)

// Issuer makes the service an issuer of download keys at the entry. Give the
// same *Issuer to Serve and ServeIngress: End reaches the sessions of both.
// The entry accepts the lines only from an application its table marks as an
// issuer (`issuer: true` in public.yml or endpoints.yml).
type Issuer struct {
	// PublicKeys are the Ed25519 public keys whose download keys are valid,
	// 1 to MaxIssuerKeys: the current one, and the one before it while keys it
	// signed are still live.
	PublicKeys []ed25519.PublicKey
	// Ended lists every key id ended whose Until is still ahead; called once
	// per session, before issuer-keys is sent, and again with backoff while
	// it fails (issuer-keys waits for it). nil means none.
	Ended func(ctx context.Context) ([]Ended, error)

	mu   sync.Mutex
	subs map[*endedQueue]struct{}
}

// Ended is a key id the issuer ended (a token redeemed or revoked) and the
// time until which the entry must refuse it: the key's expiry.
type Ended struct {
	// ID is the key id as text, base64url of its 16 bytes (22 characters).
	ID    string
	Until time.Time
}

// EndedID is one entry of an ended line.
type EndedID struct {
	ID    string `json:"id"`
	Until int64  `json:"until"`
}

// End tells every open session that id is ended until until. It never
// blocks; a session that is not past its claim yet sends it with the backlog.
// An id that is not 22 base64url characters of 16 bytes, or an until that has
// passed, is not sent.
func (i *Issuer) End(id string, until time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for q := range i.subs {
		q.push(Ended{ID: id, Until: until})
	}
}

func (i *Issuer) check() error {
	if len(i.PublicKeys) == 0 || len(i.PublicKeys) > MaxIssuerKeys {
		return fmt.Errorf("publicclaim: Issuer.PublicKeys holds %d keys, not 1 to %d", len(i.PublicKeys), MaxIssuerKeys)
	}
	for _, k := range i.PublicKeys {
		if len(k) != ed25519.PublicKeySize {
			return errors.New("publicclaim: an Issuer.PublicKeys entry is not an Ed25519 public key")
		}
	}
	return nil
}

func (i *Issuer) subscribe() *endedQueue {
	q := &endedQueue{signal: make(chan struct{}, 1)}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.subs == nil {
		i.subs = map[*endedQueue]struct{}{}
	}
	i.subs[q] = struct{}{}
	return q
}

func (i *Issuer) unsubscribe(q *endedQueue) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.subs, q)
}

// endedQueue is what End left for one session.
type endedQueue struct {
	mu       sync.Mutex
	pending  []Ended
	overflow bool
	signal   chan struct{}
}

func (q *endedQueue) push(e Ended) {
	q.mu.Lock()
	if len(q.pending) >= maxPendingEnded {
		q.pending, q.overflow = nil, true
	} else if !q.overflow {
		q.pending = append(q.pending, e)
	}
	q.mu.Unlock()
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

func (q *endedQueue) take() ([]Ended, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	p, o := q.pending, q.overflow
	q.pending, q.overflow = nil, false
	return p, o
}

// issue sends the issuer's lines on one session: the ended backlog, then
// issuer-keys, then each key id ended from then on. It returns when ctx ends
// or a line cannot be sent (the session ends).
func (c *claimer) issue(ctx context.Context, ctl *control, log *slog.Logger) {
	iss := c.opts.Issuer
	// Subscribed before the backlog is read, so no key ended meanwhile is
	// missed; one in both is sent twice, which the entry takes as once.
	q := iss.subscribe()
	defer iss.unsubscribe(q)
	keys := make([]string, len(iss.PublicKeys))
	for n, k := range iss.PublicKeys {
		keys[n] = base64.RawURLEncoding.EncodeToString(k)
	}
	keysSent := false
	backlogDue := true
	backoff := firstBackoff
	var retry <-chan time.Time
	failing := false
	for {
		if backlogDue {
			backlogDue = false
			list, err := c.backlog(ctx)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				if !failing {
					failing = true
					log.Warn("the issuer's ended keys could not be read; trying again with backoff, issuer-keys waits for them. Said once until it succeeds.", "error", err)
				}
				retry = time.After(backoff)
				backoff = min(backoff*2, maxBackoff)
			default:
				failing, backoff = false, firstBackoff
				if c.sendEnded(ctl, list, log) != nil {
					return
				}
				if !keysSent {
					if ctl.send(Message{Op: "issuer-keys", Keys: keys}) != nil {
						return
					}
					keysSent = true
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-retry:
			retry, backlogDue = nil, true
		case <-q.signal:
			pending, overflow := q.take()
			if overflow {
				// More ended than one session holds: the backlog has them all.
				backlogDue = retry == nil
				continue
			}
			if c.sendEnded(ctl, pending, log) != nil {
				return
			}
		}
	}
}

func (c *claimer) backlog(ctx context.Context) ([]Ended, error) {
	if c.opts.Issuer.Ended == nil {
		return nil, nil
	}
	call, cancel := context.WithTimeout(ctx, endedCallTimeout)
	defer cancel()
	return c.opts.Issuer.Ended(call)
}

// sendEnded sends the entries whose until is ahead and whose id is well-formed,
// in lines of at most MaxEndedPerLine; nothing when none is left.
func (c *claimer) sendEnded(ctl *control, list []Ended, log *slog.Logger) error {
	now := time.Now()
	line := make([]EndedID, 0, min(len(list), MaxEndedPerLine))
	bad := 0
	for _, e := range list {
		if !keyIDText(e.ID) {
			bad++
			continue
		}
		until := e.Until.Unix()
		if e.Until.After(time.Unix(until, 0)) {
			until++ // to the second, rounded up: never refused for less
		}
		if until <= now.Unix() {
			continue
		}
		line = append(line, EndedID{ID: e.ID, Until: until})
		if len(line) == MaxEndedPerLine {
			if err := ctl.send(Message{Op: "ended", Ended: line}); err != nil {
				return err
			}
			line = line[:0]
		}
	}
	if bad > 0 {
		log.Warn("ended key ids that are not 22 base64url characters of 16 bytes were not sent", "count", bad)
	}
	if len(line) == 0 {
		return nil
	}
	return ctl.send(Message{Op: "ended", Ended: line})
}

// keyIDText reports whether s is a key id as text: unpadded base64url of 16
// bytes, canonical.
func keyIDText(s string) bool {
	if len(s) != 22 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == 16
}
