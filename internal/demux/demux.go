// Package demux splits the packets of one connection by protocol (RFC 7983, RFC 5761).
package demux

import (
	"net"
	"sync"
	"time"

	"github.com/pion/transport/v5/packetio"
)

// Kind is the protocol of a packet.
type Kind int

// Packet kinds.
const (
	KindUnknown Kind = iota
	KindSTUN
	KindZRTP
	KindDTLS
	KindTURN
	KindRTP
	KindRTCP
)

func (k Kind) String() string {
	switch k {
	case KindSTUN:
		return "STUN"
	case KindZRTP:
		return "ZRTP"
	case KindDTLS:
		return "DTLS"
	case KindTURN:
		return "TURN"
	case KindRTP:
		return "RTP"
	case KindRTCP:
		return "RTCP"
	default:
		return "unknown"
	}
}

// Classify returns the kind of a packet from its first byte (RFC 7983) and, for RTP and RTCP, its payload type (RFC 5761).
func Classify(b []byte) Kind {
	if len(b) == 0 {
		return KindUnknown
	}
	switch c := b[0]; {
	case c <= 3:
		return KindSTUN
	case c >= 16 && c <= 19:
		return KindZRTP
	case c >= 20 && c <= 63:
		return KindDTLS
	case c >= 64 && c <= 79:
		return KindTURN
	case c >= 128 && c <= 191:
		if len(b) < 2 {
			return KindUnknown
		}
		if b[1] >= 192 && b[1] <= 223 {
			return KindRTCP
		}
		return KindRTP
	default:
		return KindUnknown
	}
}

// receiveMTU is the largest packet the demux reads.
const receiveMTU = 8192

// maxBufferSize bounds the bytes queued per endpoint.
const maxBufferSize = 1000 * 1000

// Handler receives a packet of a kind without an endpoint and the time it was read.
// b is valid only until the handler returns.
type Handler func(kind Kind, b []byte, received time.Time)

// Demux reads packets from a connection and queues each on the endpoint of its kind.
type Demux struct {
	conn      net.Conn
	endpoints map[Kind]*Endpoint
	handler   Handler
	done      chan struct{}
	closeOnce sync.Once
}

// New starts demultiplexing conn into one endpoint per kind. Packets of other kinds are dropped.
func New(conn net.Conn, kinds ...Kind) *Demux {
	return NewHandler(conn, nil, kinds...)
}

// NewHandler is like New but passes packets of other kinds to h on the read goroutine.
func NewHandler(conn net.Conn, h Handler, kinds ...Kind) *Demux {
	d := &Demux{conn: conn, endpoints: map[Kind]*Endpoint{}, handler: h, done: make(chan struct{})}
	for _, k := range kinds {
		buf := packetio.NewBuffer()
		buf.SetLimitSize(maxBufferSize)
		d.endpoints[k] = &Endpoint{demux: d, buf: buf}
	}
	go d.readLoop()
	return d
}

// Endpoint returns the endpoint for kind, or nil if New was not given kind.
func (d *Demux) Endpoint(kind Kind) *Endpoint { return d.endpoints[kind] }

// Done is closed when the read loop has stopped.
func (d *Demux) Done() <-chan struct{} { return d.done }

// Close closes the connection and all endpoints.
func (d *Demux) Close() error {
	var err error
	d.closeOnce.Do(func() {
		err = d.conn.Close()
		for _, e := range d.endpoints {
			_ = e.buf.Close()
		}
	})
	return err
}

func (d *Demux) readLoop() {
	defer close(d.done)
	defer d.Close()
	b := make([]byte, receiveMTU)
	for {
		n, err := d.conn.Read(b)
		if err != nil {
			return
		}
		now := time.Now()
		kind := Classify(b[:n])
		if e := d.endpoints[kind]; e != nil {
			// Full or closed endpoints drop the packet.
			_, _ = e.buf.Write(b[:n], nil)
		} else if d.handler != nil {
			d.handler(kind, b[:n], now)
		}
	}
}

// Endpoint is the connection for one packet kind. Writes go to the underlying connection.
type Endpoint struct {
	demux *Demux
	buf   *packetio.Buffer
}

// Read reads one packet.
func (e *Endpoint) Read(p []byte) (int, error) {
	n, _, err := e.buf.Read(p, nil)
	return n, err
}

// ReadFrom reads one packet and reports the remote address of the connection.
func (e *Endpoint) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := e.Read(p)
	return n, e.RemoteAddr(), err
}

// Write writes one packet to the underlying connection.
func (e *Endpoint) Write(p []byte) (int, error) { return e.demux.conn.Write(p) }

// WriteTo writes one packet to the underlying connection and ignores addr.
func (e *Endpoint) WriteTo(p []byte, _ net.Addr) (int, error) { return e.Write(p) }

// Close closes the endpoint only.
func (e *Endpoint) Close() error { return e.buf.Close() }

// LocalAddr returns the local address of the underlying connection.
func (e *Endpoint) LocalAddr() net.Addr { return e.demux.conn.LocalAddr() }

// RemoteAddr returns the remote address of the underlying connection.
func (e *Endpoint) RemoteAddr() net.Addr { return e.demux.conn.RemoteAddr() }

// SetDeadline sets the read deadline. Writes have no deadline.
func (e *Endpoint) SetDeadline(t time.Time) error { return e.buf.SetReadDeadline(t) }

// SetReadDeadline sets the read deadline.
func (e *Endpoint) SetReadDeadline(t time.Time) error { return e.buf.SetReadDeadline(t) }

// SetWriteDeadline is a no-op.
func (e *Endpoint) SetWriteDeadline(time.Time) error { return nil }
