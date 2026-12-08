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
	yamuxMaxTrackStream = 1 << 16
)

var (
	// ErrPingFlood ends a connection whose peer sent pings faster than allowed.
	ErrPingFlood = errors.New("publicclaim: the peer sent pings faster than allowed")
	// ErrBufferedTooMuch ends a connection whose peer sent more data than the
	// session has read, past the session's bound.
	ErrBufferedTooMuch = errors.New("publicclaim: the peer sent more unread data than the session allows")
)

// Defaults of Limits.
const (
	DefaultPingsPerSecond = 5
	DefaultPingBurst      = 20
	DefaultMaxBuffered    = 8 << 20
)

// Limits bound what the peer of a yamux session can make this side hold.
// A zero field takes its default.
type Limits struct {
	// PingsPerSecond and PingBurst bound ping requests.
	PingsPerSecond, PingBurst int
	// MaxBuffered bounds the bytes received on all streams together and
	// not yet read.
	MaxBuffered int64
}

// LimitSession wraps the connection under a yamux session. It reads the frame
// headers as they pass both ways and changes no byte. It closes the
// connection when the peer:
//
//   - sends ping requests faster than the limits allow: hashicorp/yamux
//     v0.1.2 starts one goroutine per ping, each blocked for up to
//     ConnectionWriteTimeout when the peer stops reading;
//   - has more data buffered on this side, over all streams, than
//     MaxBuffered: yamux gives each stream a fixed 256 KiB window, so many
//     streams nobody reads could hold far more memory.
//
// Data counts from its arrival until this side returns window for it, or
// the stream ends (a reset either way, or FIN both ways). Both sides of the
// qits-public session can use it: the client here, and qits-public itself,
// which may import this package (qits-3523).
func LimitSession(c net.Conn, l Limits) net.Conn {
	if l.PingsPerSecond <= 0 {
		l.PingsPerSecond = DefaultPingsPerSecond
	}
	if l.PingBurst <= 0 {
		l.PingBurst = DefaultPingBurst
	}
	if l.MaxBuffered <= 0 {
		l.MaxBuffered = DefaultMaxBuffered
	}
	return &limited{Conn: c, l: l, tokens: float64(l.PingBurst), last: time.Now(),
		streams: map[uint32]*tracked{}}
}

type tracked struct {
	unread        int64
	finIn, finOut bool
}

// frames follows frame boundaries over one direction of the byte stream.
type frames struct {
	head [yamuxHeader]byte
	have int
	skip uint32
}

// next feeds b and calls on for each complete header.
func (f *frames) next(b []byte, on func(typ byte, flags uint16, id, length uint32) error) error {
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
		flags := binary.BigEndian.Uint16(f.head[2:4])
		id := binary.BigEndian.Uint32(f.head[4:8])
		length := binary.BigEndian.Uint32(f.head[8:12])
		if typ == yamuxTypeData {
			f.skip = length
		}
		if err := on(typ, flags, id, length); err != nil {
			return err
		}
	}
	return nil
}

type limited struct {
	net.Conn
	l Limits

	mu       sync.Mutex
	in, out  frames
	tokens   float64
	last     time.Time
	streams  map[uint32]*tracked
	buffered int64
	err      error
}

func (p *limited) Read(b []byte) (int, error) {
	n, err := p.Conn.Read(b)
	if n > 0 {
		if ferr := p.scan(b[:n], true); ferr != nil {
			_ = p.Conn.Close()
			return 0, ferr
		}
	}
	return n, err
}

func (p *limited) Write(b []byte) (int, error) {
	n, err := p.Conn.Write(b)
	if n > 0 {
		_ = p.scan(b[:n], false)
	}
	return n, err
}

func (p *limited) scan(b []byte, incoming bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	f, on := &p.out, p.sent
	if incoming {
		f, on = &p.in, p.received
	}
	if err := f.next(b, on); err != nil {
		p.err = err
		return err
	}
	return nil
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
	p.buffered -= t.unread
	delete(p.streams, id)
}

func (p *limited) received(typ byte, flags uint16, id, length uint32) error {
	if typ == yamuxTypePing {
		if flags&yamuxFlagSYN == 0 {
			return nil
		}
		now := time.Now()
		p.tokens = min(float64(p.l.PingBurst), p.tokens+now.Sub(p.last).Seconds()*float64(p.l.PingsPerSecond))
		p.last = now
		if p.tokens < 1 {
			return ErrPingFlood
		}
		p.tokens--
		return nil
	}
	if typ != yamuxTypeData && typ != yamuxTypeWindowUpd {
		return nil
	}
	t := p.stream(id, flags)
	if t == nil {
		return nil
	}
	if typ == yamuxTypeData {
		t.unread += int64(length)
		p.buffered += int64(length)
		if p.buffered > p.l.MaxBuffered {
			return ErrBufferedTooMuch
		}
	}
	if flags&yamuxFlagFIN != 0 {
		t.finIn = true
	}
	if flags&yamuxFlagRST != 0 || (t.finIn && t.finOut) {
		p.end(id, t)
	}
	return nil
}

func (p *limited) sent(typ byte, flags uint16, id, length uint32) error {
	if typ != yamuxTypeData && typ != yamuxTypeWindowUpd {
		return nil
	}
	t := p.stream(id, flags)
	if t == nil {
		return nil
	}
	if typ == yamuxTypeWindowUpd {
		// Window returned: the bytes were read.
		freed := min(int64(length), t.unread)
		t.unread -= freed
		p.buffered -= freed
	}
	if flags&yamuxFlagFIN != 0 {
		t.finOut = true
	}
	if flags&yamuxFlagRST != 0 || (t.finIn && t.finOut) {
		p.end(id, t)
	}
	return nil
}
