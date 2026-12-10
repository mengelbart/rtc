package transport

import (
	"log/slog"
	"net"
	"strings"

	"github.com/mengelbart/webrtc-go/internal/dtls"
	"github.com/mengelbart/webrtc-go/internal/ice"
	"github.com/mengelbart/webrtc-go/internal/pionlog"
)

// MuxConfig configures a Mux.
type MuxConfig struct {
	// Logger receives the mux's log output. Nil uses slog.Default.
	Logger *slog.Logger
}

// Mux multiplexes the ICE, DTLS and SRTP traffic of many transports over one
// UDP socket. Transports are told apart by ICE username and remote address.
type Mux struct {
	m *ice.UDPMux
}

// NewMux creates a mux on conn. Closing the mux closes conn.
func NewMux(conn net.PacketConn, cfg MuxConfig) (*Mux, error) {
	m, err := ice.NewUDPMux(conn, pionlog.Factory(cfg.Logger))
	if err != nil {
		return nil, err
	}
	return &Mux{m: m}, nil
}

// ListenMux opens a UDP socket on addr and creates a mux on it.
func ListenMux(addr string, cfg MuxConfig) (*Mux, error) {
	m, err := ice.ListenUDPMux(addr, pionlog.Factory(cfg.Logger))
	if err != nil {
		return nil, err
	}
	return &Mux{m: m}, nil
}

// LocalAddr returns the local address of the socket.
func (m *Mux) LocalAddr() net.Addr { return m.m.LocalAddr() }

// Close closes the mux and its socket. Transports on it stop receiving.
func (m *Mux) Close() error { return m.m.Close() }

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
