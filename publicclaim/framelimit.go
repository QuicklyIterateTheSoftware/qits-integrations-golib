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
	// ErrPeerNotReading ends a connection on which a write made no progress
	// for the write timeout: the proof that the peer does not read.
	ErrPeerNotReading = errors.New("publicclaim: a write to the peer made no progress for the write timeout")
)

// maxWaitingResets bounds the resets that wait to be written, one per
// stream. Past it a reset is dropped: an unsent reset only delays cleanup
// (the stream stays until its own timeout), so a slow peer never ends the
// session through it.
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
	// WriteTimeout bounds each write to the peer; a write with no progress
	// for this long ends the session. Default: DefaultWriteTimeout.
	WriteTimeout time.Duration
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
//     An admitted stream keeps its own window; a refused one (see Refuse)
//     has its later data dropped.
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
	if l.WriteTimeout <= 0 {
		l.WriteTimeout = DefaultWriteTimeout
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
	// refused: its data is dropped; old: refused longer than refuseGrace
	// ago and still open.
	admitted, refused, old bool
}

// refuseGrace is how long a correct peer may take to close a refused
// stream. One still open after it counts as lingering.
const refuseGrace = 2 * time.Second

type refusal struct {
	id uint32
	t  *tracked
	at time.Time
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

	mu            sync.Mutex
	in, out       frames
	tokens        float64
	last          time.Time
	streams       map[uint32]*tracked
	buffered      int64
	err           error
	resets        []uint32        // resets for the peer, written at the next frame boundary
	waiting       map[uint32]bool // the ids in resets: one reset per stream
	resetN        int             // streams reset over the bound, for the log
	resetsDropped int             // resets not sent: the queue was full
	young         []refusal       // refused streams within refuseGrace, oldest first
	lingering     int             // refused streams open past refuseGrace
	wake          chan struct{}   // wakes the one flusher; buffer 1
	done          chan struct{}   // closed with the connection
	closing       sync.Once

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
		act, err := p.received(typ, flags, id, length)
		if err != nil {
			p.err = err
			return nil, err
		}
		if act == framePass {
			out = append(out, f.head[:]...)
			continue
		}
		if act == frameStrip {
			// A refused stream: its data is dropped, its flags (a FIN)
			// still reach yamux, in a frame with no data.
			f.swallow = true
			var h [yamuxHeader]byte
			copy(h[:8], f.head[:8])
			out = append(out, h[:]...)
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

// What becomes of a frame from the peer.
const (
	framePass  = iota // passed on
	frameReset        // its stream is reset both ways, the frame dropped
	frameStrip        // its data dropped, its flags passed on
)

// received accounts for one frame from the peer.
func (p *limited) received(typ byte, flags uint16, id, length uint32) (int, error) {
	if typ == yamuxTypePing {
		if flags&yamuxFlagSYN == 0 {
			return framePass, nil
		}
		now := time.Now()
		p.tokens = min(float64(p.l.PingBurst), p.tokens+now.Sub(p.last).Seconds()*float64(p.l.PingsPerSecond))
		p.last = now
		if p.tokens < 1 {
			return frameReset, ErrPingFlood
		}
		p.tokens--
		return framePass, nil
	}
	if typ != yamuxTypeData && typ != yamuxTypeWindowUpd {
		return framePass, nil
	}
	t := p.stream(id, flags)
	if t == nil {
		return framePass, nil
	}
	act := framePass
	if typ == yamuxTypeData && length > 0 {
		if t.refused {
			// A refused stream never needs data: it is dropped, not kept;
			// its flags are still handled below.
			act = frameStrip
		} else if !t.admitted && p.buffered+int64(length) > p.l.MaxBuffered {
			p.end(id, t)
			p.resetN++
			if err := p.queueReset(id); err != nil {
				return frameReset, err
			}
			return frameReset, nil
		} else {
			t.unread += int64(length)
			if !t.admitted {
				p.buffered += int64(length)
			}
		}
	}
	if flags&yamuxFlagFIN != 0 {
		t.finIn = true
	}
	if flags&yamuxFlagRST != 0 || (t.finIn && t.finOut) {
		p.end(id, t)
	}
	return act, nil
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
	if t.old {
		p.lingering--
		t.old = false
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

// Refuse marks a stream this side will not serve: its later data is
// dropped before yamux sees it (its flags still pass), so it holds nothing
// more, and its 503 still reaches the peer. What it already holds leaves
// the shared bound at once.
func (p *limited) Refuse(id uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.streams[id]
	if t == nil || t.refused {
		return
	}
	t.refused = true
	// What it holds leaves the shared bound now; nothing more is counted.
	if !t.admitted {
		p.buffered -= t.unread
		t.admitted = true
	}
	t.unread = 0
	p.young = append(p.young, refusal{id: id, t: t, at: time.Now()})
}

// Lingering counts refused streams the peer kept open past refuseGrace.
// A correct peer closes a refused stream at once, so only a hostile one
// makes this grow, whatever its clients do.
func (p *limited) Lingering() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	cutoff := time.Now().Add(-refuseGrace)
	i := 0
	for ; i < len(p.young) && p.young[i].at.Before(cutoff); i++ {
		r := p.young[i]
		if p.streams[r.id] == r.t {
			r.t.old = true
			p.lingering++
		}
	}
	if i > 0 {
		p.young = append(p.young[:0], p.young[i:]...)
	}
	return p.lingering
}

func (p *limited) Write(b []byte) (int, error) {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	n, err := p.write(b)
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

// write writes with the write timeout; wmu is held. A write that made no
// progress in time is the proof that the peer does not read.
func (p *limited) write(b []byte) (int, error) {
	_ = p.Conn.SetWriteDeadline(time.Now().Add(p.l.WriteTimeout))
	n, err := p.Conn.Write(b)
	var ne net.Error
	if err != nil && errors.As(err, &ne) && ne.Timeout() {
		p.mu.Lock()
		if p.err == nil {
			p.err = ErrPeerNotReading
		}
		p.mu.Unlock()
		_ = p.Close()
		err = ErrPeerNotReading
	}
	return n, err
}

// queueReset queues one reset for the peer and wakes the flusher; mu is
// held. Past maxWaitingResets the reset is dropped, never the session.
func (p *limited) queueReset(id uint32) error {
	if p.waiting[id] {
		return nil
	}
	if len(p.resets) >= maxWaitingResets {
		p.resetsDropped++
		return nil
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
	_, err := p.write(buf)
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
