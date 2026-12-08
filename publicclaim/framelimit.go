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
	yamuxHeader   = 12
	yamuxTypeData = 0
	yamuxTypePing = 2
	yamuxFlagSYN  = 1
)

// ErrPingFlood ends a connection whose peer sent pings faster than allowed.
var ErrPingFlood = errors.New("publicclaim: the peer sent pings faster than allowed")

// Default ping bounds of LimitPings.
const (
	DefaultPingsPerSecond = 5
	DefaultPingBurst      = 20
)

// LimitPings wraps the connection under a yamux session and ends it when the
// peer sends ping requests faster than perSecond (a bucket of burst,
// refilled continuously). hashicorp/yamux v0.1.2 starts one goroutine per
// ping request it receives, each blocked for up to ConnectionWriteTimeout
// when the peer stops reading; this bounds them (qits-3523). It reads the
// frame headers as they pass and changes no byte.
//
// Both sides of the qits-public session can use it: the client here, and
// qits-public itself, which may import this package.
func LimitPings(c net.Conn, perSecond, burst int) net.Conn {
	if perSecond <= 0 {
		perSecond = DefaultPingsPerSecond
	}
	if burst <= 0 {
		burst = DefaultPingBurst
	}
	return &pingLimit{Conn: c, perSecond: float64(perSecond), burst: float64(burst),
		tokens: float64(burst), last: time.Now()}
}

type pingLimit struct {
	net.Conn
	perSecond, burst float64

	mu     sync.Mutex
	tokens float64
	last   time.Time
	head   [yamuxHeader]byte
	have   int    // header bytes seen of the current frame
	skip   uint32 // data bytes left of the current frame
	err    error
}

func (p *pingLimit) Read(b []byte) (int, error) {
	n, err := p.Conn.Read(b)
	if n > 0 {
		if ferr := p.scan(b[:n]); ferr != nil {
			_ = p.Conn.Close()
			return 0, ferr
		}
	}
	return n, err
}

// scan follows the frame boundaries over the bytes read.
func (p *pingLimit) scan(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	for len(b) > 0 {
		if p.skip > 0 {
			k := min(uint32(len(b)), p.skip)
			p.skip -= k
			b = b[k:]
			continue
		}
		k := copy(p.head[p.have:], b)
		p.have += k
		b = b[k:]
		if p.have < yamuxHeader {
			return nil
		}
		p.have = 0
		typ := p.head[1]
		flags := binary.BigEndian.Uint16(p.head[2:4])
		length := binary.BigEndian.Uint32(p.head[8:12])
		if typ == yamuxTypeData {
			p.skip = length
		}
		if typ == yamuxTypePing && flags&yamuxFlagSYN != 0 {
			now := time.Now()
			p.tokens = min(p.burst, p.tokens+now.Sub(p.last).Seconds()*p.perSecond)
			p.last = now
			if p.tokens < 1 {
				p.err = ErrPingFlood
				return p.err
			}
			p.tokens--
		}
	}
	return nil
}
