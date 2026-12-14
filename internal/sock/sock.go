// Package sock wraps a net.PacketConn so that ECN codepoints and receive times travel with each packet through Pion's UDP mux.
//
// Pion's mux hands non-STUN packets to an ICE connection as plain bytes. Conn
// appends a trailer with the metadata to every non-STUN packet it reads and
// StripConn removes it again on the ICE connection.
package sock

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mengelbart/netsim"
	"github.com/mengelbart/rtc/internal/demux"
	"github.com/pion/stun/v5"
)

// trailerLen is the size of the trailer: one ECN byte and the receive time in Unix nanoseconds.
const trailerLen = 9

// Meta is the metadata of one received packet.
type Meta struct {
	// ECN is the ECN codepoint of the IP packet.
	ECN uint8
	// Received is the time the packet was read from the socket.
	Received time.Time
}

// ecnIO reads and writes packets with ECN codepoints.
type ecnIO interface {
	readFrom(b []byte) (n int, addr net.Addr, ecn uint8, err error)
	writeTo(b []byte, addr net.Addr, ecn uint8) (int, error)
}

// Conn is a net.PacketConn that reads and writes ECN codepoints if the wrapped conn supports it.
type Conn struct {
	conn  net.PacketConn
	io    ecnIO
	owned bool

	// readMu lets Close wait for an in-flight read before releasing the socket.
	readMu    sync.Mutex
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error

	pendingMu sync.Mutex
	pending   map[netip.AddrPort]uint8
}

// Wrap wraps conn. Close closes conn only if owned is set.
//
// ECN is available on *net.UDPConn on Linux and on netsim PacketConns.
// Other conns read ECN as not-ECT and write without ECN.
func Wrap(conn net.PacketConn, owned bool) *Conn {
	c := &Conn{conn: conn, owned: owned, pending: map[netip.AddrPort]uint8{}}
	switch pc := conn.(type) {
	case *net.UDPConn:
		c.io = newUDPECN(pc)
	case netsimConn:
		c.io = netsimIO{pc}
	}
	return c
}

// netsimConn is implemented by netsim.PacketConn and netsim.OOBConn.
type netsimConn interface {
	net.PacketConn
	ReadFromECN(b []byte) (int, net.Addr, netsim.ECN, error)
	WriteToECN(b []byte, addr net.Addr, ecn netsim.ECN) (int, error)
}

type netsimIO struct{ c netsimConn }

func (n netsimIO) readFrom(b []byte) (int, net.Addr, uint8, error) {
	k, a, e, err := n.c.ReadFromECN(b)
	return k, a, uint8(e), err
}

func (n netsimIO) writeTo(b []byte, addr net.Addr, ecn uint8) (int, error) {
	return n.c.WriteToECN(b, addr, netsim.ECN(ecn))
}

// ECNSupported reports whether the conn reads and writes ECN codepoints.
func (c *Conn) ECNSupported() bool { return c.io != nil }

// ReadFrom reads one packet. Non-STUN packets carry the metadata trailer, so b must be larger than the trailer.
func (c *Conn) ReadFrom(b []byte) (int, net.Addr, error) {
	if len(b) <= trailerLen {
		return 0, nil, io.ErrShortBuffer
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if c.closed.Load() {
		return 0, nil, net.ErrClosed
	}
	payload := b[:len(b)-trailerLen]
	var (
		n    int
		addr net.Addr
		ecn  uint8
		err  error
	)
	if c.io != nil {
		n, addr, ecn, err = c.io.readFrom(payload)
	} else {
		n, addr, err = c.conn.ReadFrom(payload)
	}
	if c.closed.Load() {
		return 0, nil, net.ErrClosed
	}
	if err != nil {
		return 0, nil, err
	}
	if stun.IsMessage(payload[:n]) {
		return n, addr, nil
	}
	b[n] = ecn & 0x3
	putTime(b[n+1:n+trailerLen], time.Now())
	return n + trailerLen, addr, nil
}

// WriteTo writes one packet. An RTP packet to an address registered with WithECN carries its codepoint.
func (c *Conn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if c.io == nil {
		return c.conn.WriteTo(b, addr)
	}
	var ecn uint8
	if demux.Classify(b) == demux.KindRTP {
		if k, ok := key(addr); ok {
			c.pendingMu.Lock()
			ecn = c.pending[k]
			c.pendingMu.Unlock()
		}
	}
	return c.io.writeTo(b, addr, ecn)
}

// WithECN calls write, which must send one RTP packet to remote through c, and marks that packet with ecn.
// Calls for the same remote must not overlap.
func (c *Conn) WithECN(remote net.Addr, ecn uint8, write func() error) error {
	k, ok := key(remote)
	if c.io == nil || ecn == 0 || !ok {
		return write()
	}
	c.pendingMu.Lock()
	c.pending[k] = ecn
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, k)
		c.pendingMu.Unlock()
	}()
	return write()
}

// Close stops reads and waits for any in-flight read. It closes the wrapped
// conn if owned. Otherwise, it clears the temporary deadline used to wake the read.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		if c.owned {
			c.closeErr = c.conn.Close()
		} else {
			c.closeErr = c.conn.SetReadDeadline(time.Now())
			// The caller may have closed the conn already.
			if errors.Is(c.closeErr, net.ErrClosed) {
				c.closeErr = nil
			}
		}
		if c.closeErr != nil {
			return
		}

		c.readMu.Lock()
		defer c.readMu.Unlock()
		if !c.owned {
			c.closeErr = c.conn.SetReadDeadline(time.Time{})
			if errors.Is(c.closeErr, net.ErrClosed) {
				c.closeErr = nil
			}
		}
	})
	return c.closeErr
}

// LocalAddr returns the local address of the wrapped conn.
func (c *Conn) LocalAddr() net.Addr { return c.conn.LocalAddr() }

// SetDeadline sets the deadlines of the wrapped conn.
func (c *Conn) SetDeadline(t time.Time) error { return c.conn.SetDeadline(t) }

// SetReadDeadline sets the read deadline of the wrapped conn.
func (c *Conn) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }

// SetWriteDeadline sets the write deadline of the wrapped conn.
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.conn.SetWriteDeadline(t) }

func key(a net.Addr) (netip.AddrPort, bool) {
	u, ok := a.(*net.UDPAddr)
	if !ok || u == nil {
		return netip.AddrPort{}, false
	}
	ap := u.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

func putTime(b []byte, t time.Time) {
	v := uint64(t.UnixNano())
	for i := 7; i >= 0; i-- {
		b[i] = byte(v)
		v >>= 8
	}
}

func getTime(b []byte) time.Time {
	var v uint64
	for i := 0; i < 8; i++ {
		v = v<<8 | uint64(b[i])
	}
	return time.Unix(0, int64(v))
}

// StripConn removes the trailer of a Conn from the packets read from an ICE connection.
type StripConn struct {
	net.Conn
	meta Meta
}

// NewStripConn wraps conn, the ICE connection over a mux on a Conn.
func NewStripConn(conn net.Conn) *StripConn { return &StripConn{Conn: conn} }

// Read reads one packet without its trailer.
func (s *StripConn) Read(p []byte) (int, error) {
	for {
		n, err := s.Conn.Read(p)
		if err != nil {
			return 0, err
		}
		if n < trailerLen {
			continue
		}
		n -= trailerLen
		s.meta = Meta{ECN: p[n], Received: getTime(p[n+1 : n+trailerLen])}
		return n, nil
	}
}

// Meta returns the metadata of the packet the last Read returned.
// It may only be called from the goroutine that calls Read.
func (s *StripConn) Meta() Meta { return s.meta }
