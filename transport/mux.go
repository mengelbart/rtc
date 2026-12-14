package transport

import (
	"log/slog"
	"net"
	"strings"

	"github.com/mengelbart/rtc/internal/dtls"
	"github.com/mengelbart/rtc/internal/ice"
	"github.com/mengelbart/rtc/internal/sock"
)

// MuxConfig configures a Mux.
type MuxConfig struct {
	// Logger receives the mux's log output. Nil uses slog.Default.
	Logger *slog.Logger
}

// Mux multiplexes the ICE, DTLS and SRTP traffic of many transports over one
// UDP socket. Conns are told apart by ICE username and remote address.
type Mux struct {
	m    *ice.UDPMux
	sock *sock.Conn
}

// NewMux creates a mux on conn, which may be a real UDP socket or a simulated
// one such as a netsim PacketConn. The mux owns reading from conn while it
// runs and writes to it from the transports. Close stops the mux but leaves
// conn open, the caller closes it.
//
// Conns on the mux advertise the local address of conn, or
// Config.PublicAddrs. ECN is read and written on a *net.UDPConn on Linux and
// on netsim PacketConns. Other conns, and other platforms, use ECNNotECT.
func NewMux(conn net.PacketConn, cfg MuxConfig) (*Mux, error) {
	return newMux(sock.Wrap(conn, false), cfg)
}

// ListenMux opens a UDP socket on addr and creates a mux on it. Close closes
// the socket.
func ListenMux(addr string, cfg MuxConfig) (*Mux, error) {
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	m, err := newMux(sock.Wrap(conn, true), cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return m, nil
}

func newMux(c *sock.Conn, cfg MuxConfig) (*Mux, error) {
	m, err := ice.NewUDPMux(c, cfg.Logger)
	if err != nil {
		return nil, err
	}
	return &Mux{m: m, sock: c}, nil
}

// ECNSupported reports whether the mux reads and writes ECN codepoints on its
// socket.
func (m *Mux) ECNSupported() bool { return m.sock.ECNSupported() }

// LocalAddr returns the local address of the socket.
func (m *Mux) LocalAddr() net.Addr { return m.m.LocalAddr() }

// Close closes the mux and waits for it to stop reading from the socket. It
// closes the socket if the mux opened it with ListenMux. After a successful
// Close, the caller can reuse a socket passed to NewMux.
func (m *Mux) Close() error {
	if err := m.m.Close(); err != nil {
		return err
	}
	// Pion closes the wrapper but discards its error.
	return m.sock.Close()
}

// Certificate is a DTLS certificate. One certificate can be shared by many
// transports, so their fingerprints are the same.
type Certificate struct {
	c *dtls.Certificate
}

// GenerateCertificate creates a self-signed ECDSA certificate.
func GenerateCertificate() (*Certificate, error) {
	c, err := dtls.GenerateCertificate()
	if err != nil {
		return nil, err
	}
	return &Certificate{c: c}, nil
}

// Fingerprint returns the SHA-256 fingerprint of the certificate.
func (c *Certificate) Fingerprint() Fingerprint {
	algo, value, _ := strings.Cut(c.c.Fingerprint(), " ")
	return Fingerprint{Algorithm: algo, Value: value}
}
