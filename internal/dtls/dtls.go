// Package dtls wraps pion/dtls as the passive DTLS-SRTP endpoint of a transport.
package dtls

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/fingerprint"
	"github.com/pion/dtls/v4/pkg/crypto/selfsign"
	"github.com/pion/logging"
)

// Certificate is the local DTLS certificate.
type Certificate struct {
	tls         tls.Certificate
	fingerprint string
}

// GenerateCertificate creates a self-signed ECDSA certificate.
func GenerateCertificate() (*Certificate, error) {
	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, err
	}
	fp, err := fingerprint.Fingerprint(leaf, crypto.SHA256)
	if err != nil {
		return nil, err
	}
	return &Certificate{tls: cert, fingerprint: "sha-256 " + strings.ToUpper(fp)}, nil
}

// Fingerprint returns the SDP fingerprint value, e.g. "sha-256 AB:CD:...".
func (c *Certificate) Fingerprint() string { return c.fingerprint }

// Session is an established DTLS association that keys SRTP.
type Session interface {
	// SRTPProtectionProfile returns the negotiated IANA SRTP protection profile.
	SRTPProtectionProfile() uint16
	// ExportKeyingMaterial exports keying material (RFC 5705).
	ExportKeyingMaterial(label string, context []byte, length int) ([]byte, error)
	Close() error
}

// SRTPProtectionProfiles are offered in order of preference.
var SRTPProtectionProfiles = []dtls.SRTPProtectionProfile{
	dtls.SRTP_AEAD_AES_256_GCM,
	dtls.SRTP_AEAD_AES_128_GCM,
	dtls.SRTP_AES128_CM_HMAC_SHA1_80,
}

// Config configures a DTLS server.
type Config struct {
	Certificate *Certificate
	// RemoteFingerprint is the peer's SDP fingerprint value, e.g. "sha-256 AB:CD:...".
	RemoteFingerprint string
	LoggerFactory     logging.LoggerFactory
}

// Accept runs the server side of a DTLS handshake over conn and returns once it completes.
func Accept(ctx context.Context, conn net.Conn, cfg Config) (Session, error) {
	if cfg.Certificate == nil {
		return nil, errors.New("dtls: config has no certificate")
	}
	algo, want, err := parseFingerprint(cfg.RemoteFingerprint)
	if err != nil {
		return nil, err
	}
	opts := []dtls.ServerOption{
		dtls.WithCertificates(cfg.Certificate.tls),
		dtls.WithSRTPProtectionProfiles(SRTPProtectionProfiles...),
		dtls.WithExtendedMasterSecret(dtls.RequireExtendedMasterSecret),
		dtls.WithClientAuth(dtls.RequireAnyClientCert),
		dtls.WithVerifyPeerCertificate(func(raw [][]byte, _ [][]*x509.Certificate) error {
			return verifyFingerprint(raw, algo, want)
		}),
	}
	if cfg.LoggerFactory != nil {
		opts = append(opts, dtls.WithLoggerFactory(cfg.LoggerFactory))
	}
	pc := &packetConn{Conn: conn, raddr: conn.RemoteAddr()}
	c, err := dtls.Server(pc, pc.raddr, opts...)
	if err != nil {
		return nil, err
	}
	if err := c.HandshakeContext(ctx); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("dtls: handshake: %w", err)
	}
	if _, ok := c.SelectedSRTPProtectionProfile(); !ok {
		_ = c.Close()
		return nil, errors.New("dtls: no SRTP protection profile negotiated")
	}
	s := &session{conn: c}
	go s.drain()
	return s, nil
}

func parseFingerprint(v string) (crypto.Hash, string, error) {
	name, value, ok := strings.Cut(strings.TrimSpace(v), " ")
	if !ok {
		return 0, "", fmt.Errorf("dtls: invalid remote fingerprint %q", v)
	}
	algo, err := fingerprint.HashFromString(strings.ToLower(name))
	if err != nil {
		return 0, "", fmt.Errorf("dtls: remote fingerprint: %w", err)
	}
	return algo, strings.TrimSpace(value), nil
}

func verifyFingerprint(raw [][]byte, algo crypto.Hash, want string) error {
	if len(raw) == 0 {
		return errors.New("dtls: peer sent no certificate")
	}
	cert, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return err
	}
	got, err := fingerprint.Fingerprint(cert, algo)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, want) {
		return errors.New("dtls: peer certificate does not match fingerprint")
	}
	return nil
}

type session struct {
	conn *dtls.Conn
}

func (s *session) SRTPProtectionProfile() uint16 {
	p, _ := s.conn.SelectedSRTPProtectionProfile()
	return uint16(p)
}

func (s *session) ExportKeyingMaterial(label string, context []byte, length int) ([]byte, error) {
	state, ok := s.conn.ConnectionState()
	if !ok {
		return nil, errors.New("dtls: no connection state")
	}
	return state.ExportKeyingMaterial(label, context, length)
}

func (s *session) Close() error { return s.conn.Close() }

// drain reads and discards application data so post-handshake records are processed.
func (s *session) drain() {
	b := make([]byte, 8192)
	for {
		if _, err := s.conn.Read(b); err != nil {
			return
		}
	}
}

// packetConn presents a connected net.Conn as the net.PacketConn pion/dtls expects.
type packetConn struct {
	net.Conn
	raddr net.Addr
}

func (c *packetConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := c.Read(p)
	return n, c.raddr, err
}

func (c *packetConn) WriteTo(p []byte, _ net.Addr) (int, error) { return c.Write(p) }
