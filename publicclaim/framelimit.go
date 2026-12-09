package publicclaim

// The limiter under the client's yamux session. What it bounds, by what
// number, and who can reach each bound (each has a test):
//
//  1. Ping requests: PingBurst at once, PingsPerSecond after. Past it the
//     session ends. Only qits-public itself sends pings.
//  2. A stream qits-public opens is admitted only when Admit says so (a
//     free slot under MaxStreams of the client). Otherwise it is reset at
//     once: its frames never reach yamux, so it holds no bytes and starts
//     no goroutine, and qits-public gets one RST. Anonymous clients reach
//     this; qits-public answers that one request with 502.
//  3. An admitted stream, and a stream this side opens (the control
//     stream), hold at most yamux's window, 256 KiB. yamux ends the session
//     if qits-public sends past it; only qits-public can.
//  4. Open streams: at most MaxOpen tracked at once (admitted, closing, the
//     control stream). A stream past it ends the session at once.
//     qits-public opens at most 32 per session, so only a hostile one gets
//     there. A frame for a stream not tracked is dropped.
//  5. Resets waiting to be written: one per stream, at most 256; past
//     that a reset is dropped (the stream ends on its own timeout).
//  6. Writes: one with no progress for WriteTimeout ends the session, the
//     proof that qits-public does not read. Nothing else ends it for a slow
//     reader.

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
	yamuxHeader        = 12
	yamuxTypeData      = 0
	yamuxTypeWindowUpd = 1
	yamuxTypePing      = 2
	yamuxFlagSYN       = 1
	yamuxFlagFIN       = 4
	yamuxFlagRST       = 8
	yamuxWindow        = 256 << 10
)

var (
	// ErrPingFlood ends a connection whose peer sent pings faster than allowed.
	ErrPingFlood = errors.New("publicclaim: the peer sent pings faster than allowed")
	// ErrTooManyStreams ends a connection whose peer holds more streams
	// open than MaxOpen.
	ErrTooManyStreams = errors.New("publicclaim: the peer holds more streams open than allowed")
	// ErrPeerNotReading ends a connection on which a write made no progress
	// for the write timeout: the proof that the peer does not read.
	ErrPeerNotReading = errors.New("publicclaim: a write to the peer made no progress for the write timeout")
)

// maxWaitingResets bounds the resets that wait to be written, one per
// stream.
const maxWaitingResets = 256

// Defaults of Limits.
const (
	DefaultPingsPerSecond = 5
	DefaultPingBurst      = 20
	DefaultMaxOpen        = 2*DefaultMaxStreams + 16
)

// Limits bound what the peer of a yamux session can make this side hold.
// A zero field takes its default.
type Limits struct {
	// PingsPerSecond and PingBurst bound ping requests.
	PingsPerSecond, PingBurst int
	// MaxOpen bounds the streams open at once; past it the session ends.
	MaxOpen int
	// WriteTimeout bounds each write to the peer; a write with no progress
	// for this long ends the session. Default: DefaultWriteTimeout.
	WriteTimeout time.Duration
	// Admit is asked once for each stream the peer opens; false resets the
	// stream at once. Release gives back the slot of a stream admitted but
	// never handed on (see Handed) when the connection closes. Nil admits
	// every stream.
	Admit   func() bool
	Release func()
}

// LimitSession wraps the connection under a yamux session. It reads the
// frame headers as they pass both ways and holds the bounds listed at the
// top of this file. Both sides of the qits-public session can use it.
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
	if l.MaxOpen <= 0 {
		l.MaxOpen = DefaultMaxOpen
	}
	if l.WriteTimeout <= 0 {
		l.WriteTimeout = DefaultWriteTimeout
	}
	if l.Admit == nil {
		l.Admit = func() bool { return true }
	}
	if l.Release == nil {
		l.Release = func() {}
	}
	p := &limited{Conn: c, l: l, tokens: float64(l.PingBurst), last: time.Now(),
		streams: map[uint32]*tracked{}, held: map[uint32]bool{}, raw: make([]byte, 32<<10),
		waiting: map[uint32]bool{}, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go p.flusher()
	return p
}

// tracked is one open stream: it ends on a reset either way, or FIN both
// ways.
type tracked struct {
	finIn, finOut bool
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

	mu      sync.Mutex
	in, out frames
	tokens  float64
	last    time.Time
	streams map[uint32]*tracked
	held    map[uint32]bool // admitted, not yet handed on: their slots
	err     error
	resets  []uint32        // resets for the peer, written at the next frame boundary
	waiting map[uint32]bool // the ids in resets: one reset per stream
	refused int             // streams reset at once, for the log
	wake    chan struct{}   // wakes the one flusher; buffer 1
	done    chan struct{}   // closed with the connection
	closing sync.Once

	wmu sync.Mutex // one writer at a time: yamux's sendLoop or a reset
}

// Read passes the frames on, without those of refused streams.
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
	out := make([]byte, 0, len(b))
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
		if typ == yamuxTypeData {
			f.skip = binary.BigEndian.Uint32(f.head[8:12])
		}
		pass, err := p.received(typ, flags, id)
		if err != nil {
			p.err = err
			return nil, err
		}
		f.swallow = !pass
		if pass {
			out = append(out, f.head[:]...)
		}
	}
	return out, nil
}

// received accounts for one frame from the peer; false: drop it.
func (p *limited) received(typ byte, flags uint16, id uint32) (bool, error) {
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
	t := p.streams[id]
	if t == nil {
		if flags&yamuxFlagSYN == 0 || flags&yamuxFlagRST != 0 {
			return false, nil // refused, ended or never opened
		}
		if len(p.streams) >= p.l.MaxOpen {
			return false, ErrTooManyStreams
		}
		if !p.l.Admit() {
			p.refused++
			p.queueReset(id)
			return false, nil
		}
		t = &tracked{}
		p.streams[id] = t
		p.held[id] = true
	}
	p.flags(id, t, flags, true)
	return true, nil
}

// flags ends a stream on a reset either way, or FIN both ways.
func (p *limited) flags(id uint32, t *tracked, flags uint16, in bool) {
	if flags&yamuxFlagFIN != 0 {
		if in {
			t.finIn = true
		} else {
			t.finOut = true
		}
	}
	if flags&yamuxFlagRST != 0 || (t.finIn && t.finOut) {
		delete(p.streams, id)
	}
}

// Handed reports that the stream was handed on: its slot now belongs to
// whoever took it. False: the connection closed and released the slot.
func (p *limited) Handed(id uint32) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.held[id] {
		return false
	}
	delete(p.held, id)
	return true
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
func (p *limited) queueReset(id uint32) {
	if p.waiting[id] || len(p.resets) >= maxWaitingResets {
		return
	}
	p.waiting[id] = true
	p.resets = append(p.resets, id)
	select {
	case p.wake <- struct{}{}:
	default: // already woken
	}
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

// Close closes the connection, ends the flusher and releases the slots of
// streams admitted but never handed on.
func (p *limited) Close() error {
	p.closing.Do(func() {
		close(p.done)
		p.mu.Lock()
		n := len(p.held)
		clear(p.held)
		p.mu.Unlock()
		for range n {
			p.l.Release()
		}
	})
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

func (p *limited) sent(typ byte, flags uint16, id, _ uint32) {
	if typ != yamuxTypeData && typ != yamuxTypeWindowUpd {
		return
	}
	t := p.streams[id]
	if t == nil {
		if flags&yamuxFlagSYN == 0 {
			return
		}
		t = &tracked{} // a stream this side opens: the control stream
		p.streams[id] = t
	}
	p.flags(id, t, flags, false)
}

// Err says why the connection was closed here, or nil.
func (p *limited) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Refused counts the streams reset at once because Admit said no.
func (p *limited) Refused() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refused
}
