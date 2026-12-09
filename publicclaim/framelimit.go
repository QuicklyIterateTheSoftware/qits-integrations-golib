package publicclaim

import (
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"
)

// yamux frame layout (hashicorp/yamux spec.md): a 12-byte header (version,
// type, flags, stream id, length); a data frame carries length bytes.
const (
	yamuxHeader         = 12
	yamuxTypeData       = 0
	yamuxTypeWindowUpd  = 1
	yamuxTypePing       = 2
	yamuxFlagSYN        = 1
	yamuxFlagFIN        = 4
	yamuxFlagRST        = 8
	yamuxWindow         = 256 << 10
	yamuxMaxTrackStream = 1 << 16
)

var (
	// ErrPingFlood ends a connection whose peer sent pings faster than allowed.
	ErrPingFlood = errors.New("publicclaim: the peer sent pings faster than allowed")
	// ErrResetsPileUp ends a connection whose peer does not read the resets
	// this side has to send it.
	ErrResetsPileUp = errors.New("publicclaim: the peer does not read; too many resets wait")
)

// maxWaitingResets bounds the resets that wait for the peer to read. Only a
// peer that stops reading lets them pile up; a correct one takes each at once.
const maxWaitingResets = 256

// Defaults of Limits.
const (
	DefaultPingsPerSecond = 5
	DefaultPingBurst      = 20
)

// Limits bound what the peer of a yamux session can make this side hold.
// A zero field takes its default.
type Limits struct {
	// PingsPerSecond and PingBurst bound ping requests.
	PingsPerSecond, PingBurst int
	// MaxBuffered bounds the bytes received and not yet read (window not
	// yet returned) on the streams the peer opened and this side has not
	// admitted yet, together. Default: 16 windows of 256 KiB. Admitted
	// streams (see Admit) and the streams this side opened are outside it:
	// yamux's window gives each its own allowance of 256 KiB, which no other
	// stream can use.
	MaxBuffered int64
}

// LimitSession wraps the connection under a yamux session. It reads the
// frame headers as they pass both ways.
//
//   - Ping requests faster than the limits close the connection:
//     hashicorp/yamux v0.1.2 starts one goroutine per ping. Only the peer
//     itself sends pings, so this cannot be caused by a client of the peer.
//   - A data frame that would put more than MaxBuffered bytes in the
//     buffers of streams not yet admitted is not passed on: its stream is
//     reset both ways (yamux here gets a reset in its place, the peer gets
//     one too) and the session goes on. yamux gives every stream a fixed
//     256 KiB window, so many streams nobody serves could hold far more.
//     An admitted stream keeps its own window; a refused one (see Refuse) is
//     reset at its first data.
//
// Data counts from its arrival until this side returns window for it, or
// the stream ends (a reset either way, or FIN both ways). Both sides of the
// qits-public session can use it: the client here, and qits-public itself,
// which may import this package (qits-3523).
func LimitSession(c net.Conn, l Limits) net.Conn {
	return newLimited(c, l)
}

func newLimited(c net.Conn, l Limits) *limited {
	if l.PingsPerSecond <= 0 {
		l.PingsPerSecond = DefaultPingsPerSecond
	}
	if l.PingBurst <= 0 {
		l.PingBurst = DefaultPingBurst
	}
	if l.MaxBuffered <= 0 {
		l.MaxBuffered = 16 * yamuxWindow
	}
	p := &limited{Conn: c, l: l, tokens: float64(l.PingBurst), last: time.Now(),
		streams: map[uint32]*tracked{}, raw: make([]byte, 32<<10),
		waiting: map[uint32]bool{}, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go p.flusher()
	return p
}

type tracked struct {
	unread        int64
	finIn, finOut bool
	// admitted: outside the shared bound (served, or opened by this side);
	// refused: reset at its first data.
	admitted, refused bool
}

// frames follows frame boundaries over one direction of the byte stream.
type frames struct {
	head    [yamuxHeader]byte
	have    int
	skip    uint32
	swallow bool // the body being skipped is not passed on
}

type limited struct {
	net.Conn
	l Limits

	// read side, used by the one goroutine that reads (yamux's recvLoop)
	raw     []byte
	pending []byte
	readErr error

	mu       sync.Mutex
	in, out  frames
	tokens   float64
	last     time.Time
	streams  map[uint32]*tracked
	buffered int64
	err      error
	resets   []uint32        // resets for the peer, written at the next frame boundary
	waiting  map[uint32]bool // the ids in resets: one reset per stream
	resetN   int             // streams reset over the bound, for the log
	wake     chan struct{}   // wakes the one flusher; buffer 1
	done     chan struct{}   // closed with the connection
	closing  sync.Once

	wmu sync.Mutex // one writer at a time: yamux's sendLoop or a reset
}

// Read passes the frames on, with a reset in place of a frame over the
// bound.
func (p *limited) Read(b []byte) (int, error) {
	for len(p.pending) == 0 {
		if p.readErr != nil {
			return 0, p.readErr
		}
		n, err := p.Conn.Read(p.raw)
		p.readErr = err
		if n > 0 {
			out, ferr := p.incoming(p.raw[:n])
			if ferr != nil {
				_ = p.Close()
				p.readErr = ferr
				return 0, ferr
			}
			p.pending = out
		}
	}
	n := copy(b, p.pending)
	p.pending = p.pending[n:]
	return n, nil
}

func (p *limited) incoming(b []byte) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	out := make([]byte, 0, len(b)+yamuxHeader)
	f := &p.in
	for len(b) > 0 {
		if f.skip > 0 {
			k := min(uint32(len(b)), f.skip)
			if !f.swallow {
				out = append(out, b[:k]...)
			}
			f.skip -= k
			b = b[k:]
			continue
		}
		k := copy(f.head[f.have:], b)
		f.have += k
		b = b[k:]
		if f.have < yamuxHeader {
			break
		}
		f.have = 0
		typ := f.head[1]
		flags := binary.BigEndian.Uint16(f.head[2:4])
		id := binary.BigEndian.Uint32(f.head[4:8])
		length := binary.BigEndian.Uint32(f.head[8:12])
		f.swallow = false
		if typ == yamuxTypeData {
			f.skip = length
		}
		pass, err := p.received(typ, flags, id, length)
		if err != nil {
			p.err = err
			return nil, err
		}
		if pass {
			out = append(out, f.head[:]...)
			continue
		}
		// Over the bound: yamux gets a reset for the stream instead of the
		// frame (a reset for a stream it does not know is ignored), and the
		// body is dropped.
		f.swallow = true
		var rst [yamuxHeader]byte
		rst[1] = yamuxTypeWindowUpd
		binary.BigEndian.PutUint16(rst[2:4], yamuxFlagRST)
		binary.BigEndian.PutUint32(rst[4:8], id)
		out = append(out, rst[:]...)
	}
	return out, nil
}

// received accounts for one frame from the peer; false: reset its stream.
func (p *limited) received(typ byte, flags uint16, id, length uint32) (bool, error) {
	if typ == yamuxTypePing {
		if flags&yamuxFlagSYN == 0 {
			return true, nil
		}
		now := time.Now()
		p.tokens = min(float64(p.l.PingBurst), p.tokens+now.Sub(p.last).Seconds()*float64(p.l.PingsPerSecond))
		p.last = now
		if p.tokens < 1 {
			return false, ErrPingFlood
		}
		p.tokens--
		return true, nil
	}
	if typ != yamuxTypeData && typ != yamuxTypeWindowUpd {
		return true, nil
	}
	t := p.stream(id, flags)
	if t == nil {
		return true, nil
	}
	if typ == yamuxTypeData && length > 0 {
		if t.refused || (!t.admitted && p.buffered+int64(length) > p.l.MaxBuffered) {
			p.end(id, t)
			p.resetN++
			if err := p.queueReset(id); err != nil {
				return false, err
			}
			return false, nil
		}
		t.unread += int64(length)
		if !t.admitted {
			p.buffered += int64(length)
		}
	}
	if flags&yamuxFlagFIN != 0 {
		t.finIn = true
	}
	if flags&yamuxFlagRST != 0 || (t.finIn && t.finOut) {
		p.end(id, t)
	}
	return true, nil
}

// stream returns the tracked stream, opening it on SYN; unknown ids are
// not tracked: yamux drops their data.
func (p *limited) stream(id uint32, flags uint16) *tracked {
	t := p.streams[id]
	if t == nil && flags&yamuxFlagSYN != 0 && len(p.streams) < yamuxMaxTrackStream {
		t = &tracked{}
		p.streams[id] = t
	}
	return t
}

func (p *limited) end(id uint32, t *tracked) {
	if !t.admitted {
		p.buffered -= t.unread
	}
	delete(p.streams, id)
}

// Admit takes a stream the peer opened out of the shared bound: it is
// served, and its own window is its allowance.
func (p *limited) Admit(id uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := p.streams[id]; t != nil && !t.admitted {
		t.admitted = true
		p.buffered -= t.unread
	}
}

// Refuse marks a stream this side will not serve: its next data resets it
// both ways. What it already holds (its request head, usually) counts in
// the shared bound until yamux lets the stream go.
func (p *limited) Refuse(id uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := p.streams[id]; t != nil {
		t.refused = true
	}
}

func (p *limited) Write(b []byte) (int, error) {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	n, err := p.Conn.Write(b)
	if n > 0 {
		p.mu.Lock()
		_ = p.out.next(b[:n], p.sent)
		p.mu.Unlock()
	}
	if err == nil {
		err = p.writeResets()
	}
	return n, err
}

// queueReset queues one reset for the peer and wakes the flusher; mu is
// held. Past maxWaitingResets the peer is not reading: the session ends.
func (p *limited) queueReset(id uint32) error {
	if p.waiting[id] {
		return nil
	}
	if len(p.resets) >= maxWaitingResets {
		return ErrResetsPileUp
	}
	p.waiting[id] = true
	p.resets = append(p.resets, id)
	select {
	case p.wake <- struct{}{}:
	default: // already woken
	}
	return nil
}

// flusher is the one goroutine that writes resets the reader queued, when
// no frame is half written. It ends with the connection.
func (p *limited) flusher() {
	for {
		select {
		case <-p.done:
			return
		case <-p.wake:
		}
		p.wmu.Lock()
		err := p.writeResets()
		p.wmu.Unlock()
		if err != nil {
			_ = p.Close()
			return
		}
	}
}

// Close closes the connection and ends the flusher.
func (p *limited) Close() error {
	p.closing.Do(func() { close(p.done) })
	return p.Conn.Close()
}

// writeResets writes the waiting resets, if the outgoing stream is at a
// frame boundary; wmu is held.
func (p *limited) writeResets() error {
	p.mu.Lock()
	if p.out.have != 0 || p.out.skip != 0 || len(p.resets) == 0 {
		p.mu.Unlock()
		return nil
	}
	ids := p.resets
	p.resets = nil
	clear(p.waiting)
	p.mu.Unlock()
	buf := make([]byte, 0, yamuxHeader*len(ids))
	for _, id := range ids {
		var rst [yamuxHeader]byte
		rst[1] = yamuxTypeWindowUpd
		binary.BigEndian.PutUint16(rst[2:4], yamuxFlagRST)
		binary.BigEndian.PutUint32(rst[4:8], id)
		buf = append(buf, rst[:]...)
	}
	_, err := p.Conn.Write(buf)
	return err
}

// next feeds b and calls on for each complete header.
func (f *frames) next(b []byte, on func(typ byte, flags uint16, id, length uint32)) error {
	for len(b) > 0 {
		if f.skip > 0 {
			k := min(uint32(len(b)), f.skip)
			f.skip -= k
			b = b[k:]
			continue
		}
		k := copy(f.head[f.have:], b)
		f.have += k
		b = b[k:]
		if f.have < yamuxHeader {
			return nil
		}
		f.have = 0
		typ := f.head[1]
		if typ == yamuxTypeData {
			f.skip = binary.BigEndian.Uint32(f.head[8:12])
		}
		on(typ, binary.BigEndian.Uint16(f.head[2:4]), binary.BigEndian.Uint32(f.head[4:8]),
			binary.BigEndian.Uint32(f.head[8:12]))
	}
	return nil
}

func (p *limited) sent(typ byte, flags uint16, id, length uint32) {
	if typ != yamuxTypeData && typ != yamuxTypeWindowUpd {
		return
	}
	t := p.stream(id, flags)
	if t == nil {
		return
	}
	if flags&yamuxFlagSYN != 0 {
		t.admitted = true // a stream this side opened: the control stream
	}
	if typ == yamuxTypeWindowUpd {
		// Window returned: the bytes were read.
		freed := min(int64(length), t.unread)
		t.unread -= freed
		if !t.admitted {
			p.buffered -= freed
		}
	}
	if flags&yamuxFlagFIN != 0 {
		t.finOut = true
	}
	if flags&yamuxFlagRST != 0 || (t.finIn && t.finOut) {
		p.end(id, t)
	}
}

// Err says why the connection was closed here, or nil.
func (p *limited) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// ResetsOverBound counts the streams reset because they passed MaxBuffered.
func (p *limited) ResetsOverBound() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resetN
}
