package dtls

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"regexp"
	"testing"
	"time"

	"github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/protocol"
	"github.com/pion/transport/v5/dpipe"
)

func TestCertificateFingerprint(t *testing.T) {
	c, err := GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^sha-256 [0-9A-F]{2}(:[0-9A-F]{2}){31}$`).MatchString(c.Fingerprint()) {
		t.Fatalf("fingerprint %q", c.Fingerprint())
	}
}

type result struct {
	s   *Session
	err error
}

// handshake runs Accept against a pion/dtls client over a pipe.
func handshake(t *testing.T, remoteFingerprint func(client *Certificate) string, clientOpts ...dtls.ClientOption) (*Session, *dtls.Conn, error) {
	t.Helper()
	server, err := GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	client, err := GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	a, b := dpipe.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res := make(chan result, 1)
	go func() {
		s, err := Accept(ctx, a, Config{Certificate: server, RemoteFingerprints: []string{remoteFingerprint(client)}})
		res <- result{s, err}
	}()

	pc := &packetConn{Conn: b, raddr: b.RemoteAddr()}
	opts := append([]dtls.ClientOption{
		dtls.WithCertificates(client.tls),
		dtls.WithSRTPProtectionProfiles(dtls.SRTP_AES128_CM_HMAC_SHA1_80),
		dtls.WithInsecureSkipVerify(true),
	}, clientOpts...)
	c, err := dtls.Client(pc, pc.raddr, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	clientErr := c.HandshakeContext(ctx)
	r := <-res
	if r.err != nil {
		return nil, nil, r.err
	}
	if clientErr != nil {
		t.Fatalf("client handshake: %v", clientErr)
	}
	t.Cleanup(func() { _ = r.s.Close() })
	return r.s, c, nil
}

func TestAccept(t *testing.T) {
	for _, version := range []protocol.Version{protocol.Version1_2, protocol.Version1_3} {
		t.Run(fmt.Sprintf("%#x", uint16(version)), func(t *testing.T) { testAccept(t, version) })
	}
}

func testAccept(t *testing.T, version protocol.Version) {
	s, c, err := handshake(t, func(client *Certificate) string { return client.Fingerprint() }, dtls.WithMaxVersion(version))
	if err != nil {
		t.Fatal(err)
	}
	if p := s.SRTPProtectionProfile(); p != uint16(dtls.SRTP_AES128_CM_HMAC_SHA1_80) {
		t.Fatalf("profile %#x", p)
	}
	serverKeys, err := s.ExportKeyingMaterial("EXTRACTOR-dtls_srtp", nil, 60)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := c.ConnectionState()
	if !ok {
		t.Fatal("no client state")
	}
	if v := state.NegotiatedVersion(); v != version {
		t.Fatalf("negotiated %#x", uint16(v))
	}
	clientKeys, err := state.ExportKeyingMaterial("EXTRACTOR-dtls_srtp", nil, 60)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(serverKeys, clientKeys) {
		t.Fatal("exported keys differ")
	}
}

func TestAcceptFingerprintMismatch(t *testing.T) {
	_, _, err := handshake(t, func(*Certificate) string {
		other, err := GenerateCertificate()
		if err != nil {
			t.Fatal(err)
		}
		return other.Fingerprint()
	})
	if err == nil {
		t.Fatal("handshake succeeded with wrong fingerprint")
	}
}

func TestParseFingerprint(t *testing.T) {
	for _, v := range []string{"", "sha-256", "md17 AA:BB"} {
		if _, _, err := parseFingerprint(v); err == nil {
			t.Errorf("parseFingerprint(%q) succeeded", v)
		}
	}
	if _, _, err := parseFingerprint("SHA-256 AA:BB"); err != nil {
		t.Errorf("uppercase algorithm: %v", err)
	}
}

var _ net.PacketConn = (*packetConn)(nil)

func TestAcceptAnyFingerprint(t *testing.T) {
	other, err := GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	server, err := GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	client, err := GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	a, b := dpipe.Pipe()
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res := make(chan result, 1)
	go func() {
		s, err := Accept(ctx, a, Config{Certificate: server, RemoteFingerprints: []string{"md17 AA", other.Fingerprint(), client.Fingerprint()}})
		res <- result{s, err}
	}()
	pc := &packetConn{Conn: b, raddr: b.RemoteAddr()}
	c, err := dtls.Client(pc, pc.raddr,
		dtls.WithCertificates(client.tls),
		dtls.WithSRTPProtectionProfiles(dtls.SRTP_AES128_CM_HMAC_SHA1_80),
		dtls.WithInsecureSkipVerify(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-res
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.s.Close()

	// The session ends when the peer closes.
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("session not done after peer close")
	}
}

// dial runs Dial against a pion/dtls server over a pipe.
func dial(t *testing.T, remoteFingerprint func(server *Certificate) string) (*Session, *dtls.Conn, error) {
	t.Helper()
	server, err := GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	client, err := GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	a, b := dpipe.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pc := &packetConn{Conn: b, raddr: b.RemoteAddr()}
	c, err := dtls.Server(pc, pc.raddr,
		dtls.WithCertificates(server.tls),
		dtls.WithSRTPProtectionProfiles(dtls.SRTP_AES128_CM_HMAC_SHA1_80),
		dtls.WithClientAuth(dtls.RequireAnyClientCert),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	serverErr := make(chan error, 1)
	go func() { serverErr <- c.HandshakeContext(ctx) }()

	s, err := Dial(ctx, a, Config{Certificate: client, RemoteFingerprints: []string{remoteFingerprint(server)}})
	if err != nil {
		return nil, nil, err
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := <-serverErr; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	return s, c, nil
}

func TestDial(t *testing.T) {
	s, c, err := dial(t, func(server *Certificate) string { return server.Fingerprint() })
	if err != nil {
		t.Fatal(err)
	}
	if p := s.SRTPProtectionProfile(); p != uint16(dtls.SRTP_AES128_CM_HMAC_SHA1_80) {
		t.Fatalf("profile %#x", p)
	}
	clientKeys, err := s.ExportKeyingMaterial("EXTRACTOR-dtls_srtp", nil, 60)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := c.ConnectionState()
	if !ok {
		t.Fatal("no server state")
	}
	serverKeys, err := state.ExportKeyingMaterial("EXTRACTOR-dtls_srtp", nil, 60)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(serverKeys, clientKeys) {
		t.Fatal("exported keys differ")
	}
}

func TestDialFingerprintMismatch(t *testing.T) {
	_, _, err := dial(t, func(*Certificate) string {
		other, err := GenerateCertificate()
		if err != nil {
			t.Fatal(err)
		}
		return other.Fingerprint()
	})
	if err == nil {
		t.Fatal("handshake succeeded with wrong fingerprint")
	}
}
