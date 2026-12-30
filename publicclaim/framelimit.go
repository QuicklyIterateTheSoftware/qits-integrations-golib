package publicclaim

// The limiter under the client's yamux session. What it bounds, by what
// number, and who can reach each bound (each has a test):
//
//  1. Ping requests: PingBurst at once, PingsPerSecond after. Past it the
//     session ends. Only qits-public itself sends pings.
//  2. A stream qits-public opens is admitted only when Admit says so (a
//     free slot under MaxStreams of the client) and fewer than MaxOpen
//     streams are open. Otherwise it is reset at once: its frames never
//     reach yamux, so it holds no bytes and starts no goroutine, and
//     qits-public gets one RST. Anonymous clients reach this; qits-public
//     answers that one request with 502.
//  3. The slot belongs to the stream's entry: it is given back exactly
//     once, when the entry ends (RST either way, or FIN both ways) and the
//     server is done with the stream (Done, after its handler returned),
//     or when the connection closes for a stream the server never took.
//  4. An admitted stream, and a stream this side opens (the control
//     stream), hold at most yamux's window, 256 KiB. yamux ends the session
//     if qits-public sends past it; only qits-public can.
//  5. Open streams: an entry exists only for a stream with a slot (or one
//     this side opened), so at most MaxStreams + 1 per session; MaxOpen
//     caps it as well where Admit admits all. qits-public itself runs at
//     most 16 requests and holds at most 32 streams per session, half-closed
//     ones included; no count of streams ends the session. A frame for a
//     stream with no entry is dropped.
//  6. Resets waiting to be written: one per stream, at most 256; past
//     that a reset is dropped (the stream ends on its own timeout).
//  7. Writes: one with no progress for WriteTimeout ends the session, the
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
	DefaultMaxOpen        = 32 + DefaultMaxStreams + 16
)

// Limits bound what the peer of a yamux session can make this side hold.
// A zero field takes its default.
type Limits struct {
	// PingsPerSecond and PingBurst bound ping requests.
	PingsPerSecond, PingBurst int
	// MaxOpen bounds the streams open at once; a stream past it is reset.
	MaxOpen int
	// WriteTimeout bounds each write to the peer; a write with no progress
	// for this long ends the session. Default: DefaultWriteTimeout.
	WriteTimeout time.Duration
	// Admit is asked once for each stream the peer opens; false resets the
	// stream at once. Release gives a slot back, exactly once per admitted
	// stream (see bound 3). Nil admits every stream.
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
		streams: map[uint32]*tracked{}, slots: map[uint32]*tracked{}, raw: make([]byte, 32<<10),
		waiting: map[uint32]bool{}, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go p.flusher()
	return p
}

// tracked is one open stream: it ends on a reset either way, or FIN both
// ways. slot: it holds a slot of Admit; handed: the server took it; done:
// the server is done with it.
type tracked struct {
	finIn, finOut, ended bool
	slot, handed, done   bool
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
	slots   map[uint32]*tracked // entries holding a slot, ended or not
	closed  bool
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
		if p.closed {
			return false, nil
		}
		if p.slots[id] != nil || len(p.streams) >= p.l.MaxOpen || !p.l.Admit() {
			p.refused++
			p.queueReset(id)
			return false, nil
		}
		t = &tracked{slot: true}
		p.streams[id] = t
		p.slots[id] = t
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
		t.ended = true
		p.release(id, t)
	}
}

// release gives the slot back once the entry ended and the server, if it
// took the stream, is done with it; mu is held.
func (p *limited) release(id uint32, t *tracked) {
	if t.slot && t.ended && (!t.handed || t.done) {
		t.slot = false
		delete(p.slots, id)
		p.l.Release()
	}
}

// Handed reports that the server takes the stream; false: its slot is
// gone already (the stream ended before, or the connection closed), so
// the stream is not served.
func (p *limited) Handed(id uint32) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.slots[id]
	if t == nil || t.handed {
		return false
	}
	t.handed = true
	return true
}

// Done reports that the server is done with a stream it took.
func (p *limited) Done(id uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := p.slots[id]; t != nil && t.handed && !t.done {
		t.done = true
		p.release(id, t)
	}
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

// Close closes the connection, ends the flusher and gives back the slots
// of streams the server never took; the others come back in Done.
func (p *limited) Close() error {
	p.closing.Do(func() {
		close(p.done)
		p.mu.Lock()
		p.closed = true
		// A stream the server took keeps its slot until its handler is
		// done (Done): a closed session does not stop a running handler.
		n := 0
		for id, t := range p.slots {
			t.ended = true
			if !t.handed || t.done {
				t.slot = false
				delete(p.slots, id)
				n++
			}
		}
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
