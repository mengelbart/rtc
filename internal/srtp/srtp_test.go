package srtp

import (
	"context"
	"crypto"
	"crypto/x509"
	"testing"
	"time"

	"github.com/mengelbart/webrtc-go/internal/demux"
	idtls "github.com/mengelbart/webrtc-go/internal/dtls"
	"github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/fingerprint"
	"github.com/pion/dtls/v4/pkg/crypto/selfsign"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
	"github.com/pion/transport/v5/dpipe"
)

// TestDTLSKeyedSession keys a server Session from a DTLS handshake and decrypts packets of a pion/srtp client.
func TestDTLSKeyedSession(t *testing.T) {
	for name, profile := range map[string]dtls.SRTPProtectionProfile{
		"AES128_CM_HMAC_SHA1_80": dtls.SRTP_AES128_CM_HMAC_SHA1_80,
		"AEAD_AES_128_GCM":       dtls.SRTP_AEAD_AES_128_GCM,
	} {
		t.Run(name, func(t *testing.T) { testDTLSKeyedSession(t, profile) })
	}
}

func testDTLSKeyedSession(t *testing.T, profile dtls.SRTPProtectionProfile) {
	a, b := dpipe.Pipe()
	server := demux.New(a, demux.KindDTLS, demux.KindRTP, demux.KindRTCP)
	client := demux.New(b, demux.KindDTLS, demux.KindRTP, demux.KindRTCP)
	defer server.Close()
	defer client.Close()

	serverCert, err := idtls.GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type result struct {
		s   idtls.Session
		err error
	}
	res := make(chan result, 1)
	go func() {
		s, err := idtls.Accept(ctx, server.Endpoint(demux.KindDTLS), idtls.Config{
			Certificate:       serverCert,
			RemoteFingerprint: fingerprintOf(t, clientCert.Certificate[0]),
		})
		res <- result{s, err}
	}()
	ep := client.Endpoint(demux.KindDTLS)
	dc, err := dtls.Client(ep, ep.RemoteAddr(),
		dtls.WithCertificates(clientCert),
		dtls.WithSRTPProtectionProfiles(profile),
		dtls.WithInsecureSkipVerify(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	if err := dc.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-res
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.s.Close()

	s, err := New(Config{
		Keys:    r.s,
		Profile: r.s.SRTPProtectionProfile(),
		RTP:     server.Endpoint(demux.KindRTP),
		RTCP:    server.Endpoint(demux.KindRTCP),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	state, _ := dc.ConnectionState()
	clientConfig := func() *srtp.Config {
		c := &srtp.Config{Profile: srtp.ProtectionProfile(profile)}
		if err := c.ExtractSessionKeysFromDTLS(&state, true); err != nil {
			t.Fatal(err)
		}
		return c
	}
	clientRTP, err := srtp.NewSessionSRTP(client.Endpoint(demux.KindRTP), clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer clientRTP.Close()
	clientRTCP, err := srtp.NewSessionSRTCP(client.Endpoint(demux.KindRTCP), clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer clientRTCP.Close()

	w, err := clientRTP.OpenWriteStream()
	if err != nil {
		t.Fatal(err)
	}
	hdr := &rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: 4711, Timestamp: 1, SSRC: 0xcafe}
	if _, err := w.WriteRTP(hdr, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	rr, err := s.AcceptRTP()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1500)
	n, got, err := rr.ReadRTP(buf)
	if err != nil {
		t.Fatal(err)
	}
	if rr.SSRC() != 0xcafe || got.SequenceNumber != 4711 || got.PayloadType != 96 || n != 12+len("payload") {
		t.Fatalf("got ssrc %#x header %+v size %d", rr.SSRC(), got, n)
	}

	wc, err := clientRTCP.OpenWriteStream()
	if err != nil {
		t.Fatal(err)
	}
	pkt, err := (&rtcp.PictureLossIndication{SenderSSRC: 0xcafe, MediaSSRC: 0xbeef}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wc.Write(pkt); err != nil {
		t.Fatal(err)
	}
	rc, err := s.AcceptRTCP()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rc.Read(buf); err != nil || n != len(pkt) {
		t.Fatalf("RTCP read %d %v", n, err)
	}
}

func fingerprintOf(t *testing.T, der []byte) string {
	t.Helper()
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprint.Fingerprint(cert, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	return "sha-256 " + fp
}
