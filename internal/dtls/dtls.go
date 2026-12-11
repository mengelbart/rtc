// Package dtls wraps pion/dtls as the DTLS-SRTP endpoint of a transport.
package dtls

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"

	"github.com/mengelbart/webrtc-go/internal/pionlog"
	"github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/fingerprint"
	"github.com/pion/dtls/v4/pkg/crypto/selfsign"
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

// srtpProtectionProfiles are offered in order of preference.
var srtpProtectionProfiles = []dtls.SRTPProtectionProfile{
	dtls.SRTP_AEAD_AES_256_GCM,
	dtls.SRTP_AEAD_AES_128_GCM,
	dtls.SRTP_AES128_CM_HMAC_SHA1_80,
}

// Config configures a DTLS endpoint.
type Config struct {
	Certificate *Certificate
	// RemoteFingerprints are the peer's SDP fingerprint values, e.g. "sha-256 AB:CD:...".
	// The peer certificate must match one of them, unsupported hash functions are skipped.
	RemoteFingerprints []string
	// Logger receives Pion log output. A nil Logger uses slog.Default.
	Logger *slog.Logger
}

// Accept runs the server side of a DTLS handshake over conn and returns once it completes.
func Accept(ctx context.Context, conn net.Conn, cfg Config) (*Session, error) {
	return establish(ctx, conn, cfg, false)
}

// Dial runs the client side of a DTLS handshake over conn and returns once it completes.
func Dial(ctx context.Context, conn net.Conn, cfg Config) (*Session, error) {
	return establish(ctx, conn, cfg, true)
}

func establish(ctx context.Context, conn net.Conn, cfg Config, client bool) (*Session, error) {
	if cfg.Certificate == nil {
		return nil, errors.New("dtls: config has no certificate")
	}
	want, err := parseFingerprints(cfg.RemoteFingerprints)
	if err != nil {
		return nil, err
	}
	verify := dtls.WithVerifyPeerCertificate(func(raw [][]byte, _ [][]*x509.Certificate) error {
		return verifyFingerprint(raw, want)
	})
	certs := dtls.WithCertificates(cfg.Certificate.tls)
	profiles := dtls.WithSRTPProtectionProfiles(srtpProtectionProfiles...)
	ems := dtls.WithExtendedMasterSecret(dtls.RequireExtendedMasterSecret)
	logs := dtls.WithLoggerFactory(pionlog.Factory(cfg.Logger))
	pc := &packetConn{Conn: conn, raddr: conn.RemoteAddr()}
	var c *dtls.Conn
	if client {
		// The peer certificate is self-signed and checked against the fingerprint only.
		c, err = dtls.Client(pc, pc.raddr, certs, profiles, ems, logs, verify, dtls.WithInsecureSkipVerify(true))
	} else {
		c, err = dtls.Server(pc, pc.raddr, certs, profiles, ems, logs, verify, dtls.WithClientAuth(dtls.RequireAnyClientCert))
	}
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
	s := &Session{conn: c, done: make(chan struct{})}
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

// remoteFingerprint is one parsed SDP fingerprint.
type remoteFingerprint struct {
	algo  crypto.Hash
	value string
}

// parseFingerprints parses the supported fingerprints of vs and fails if none is left.
func parseFingerprints(vs []string) ([]remoteFingerprint, error) {
	var fps []remoteFingerprint
	var firstErr error
	for _, v := range vs {
		algo, value, err := parseFingerprint(v)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		fps = append(fps, remoteFingerprint{algo, value})
	}
	if len(fps) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, errors.New("dtls: no remote fingerprint")
	}
	return fps, nil
}

func verifyFingerprint(raw [][]byte, want []remoteFingerprint) error {
	if len(raw) == 0 {
		return errors.New("dtls: peer sent no certificate")
	}
	cert, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return err
	}
	for _, fp := range want {
		got, err := fingerprint.Fingerprint(cert, fp.algo)
		if err != nil {
			return err
		}
		if strings.EqualFold(got, fp.value) {
			return nil
		}
	}
	return errors.New("dtls: peer certificate does not match fingerprint")
}

// Session is an established DTLS association that keys SRTP.
type Session struct {
	conn *dtls.Conn
	done chan struct{}
}

// SRTPProtectionProfile returns the negotiated IANA SRTP protection profile.
func (s *Session) SRTPProtectionProfile() uint16 {
	p, _ := s.conn.SelectedSRTPProtectionProfile()
	return uint16(p)
}

// ExportKeyingMaterial exports keying material (RFC 5705).
func (s *Session) ExportKeyingMaterial(label string, context []byte, length int) ([]byte, error) {
	state, ok := s.conn.ConnectionState()
	if !ok {
		return nil, errors.New("dtls: no connection state")
	}
	return state.ExportKeyingMaterial(label, context, length)
}

// Done is closed when the association ends, e.g. after a close_notify from the peer.
func (s *Session) Done() <-chan struct{} { return s.done }

// Close closes the association.
func (s *Session) Close() error { return s.conn.Close() }

// drain reads and discards application data so post-handshake records are processed.
func (s *Session) drain() {
	defer close(s.done)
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
