package srtp

import (
	"bytes"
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

// TestDTLSKeyedSession keys a server Context from a DTLS handshake and exchanges packets with a pion/srtp client.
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
		s   *idtls.Session
		err error
	}
	res := make(chan result, 1)
	go func() {
		s, err := idtls.Accept(ctx, server.Endpoint(demux.KindDTLS), idtls.Config{
			Certificate:        serverCert,
			RemoteFingerprints: []string{fingerprintOf(t, clientCert.Certificate[0])},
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

	s, err := New(r.s, r.s.SRTPProtectionProfile(), false)
	if err != nil {
		t.Fatal(err)
	}

	state, _ := dc.ConnectionState()
	keys := srtp.Config{Profile: srtp.ProtectionProfile(profile)}
	if err := keys.ExtractSessionKeysFromDTLS(&state, true); err != nil {
		t.Fatal(err)
	}
	clientTx, err := srtp.CreateContext(keys.Keys.LocalMasterKey, keys.Keys.LocalMasterSalt, keys.Profile)
	if err != nil {
		t.Fatal(err)
	}
	clientRx, err := srtp.CreateContext(keys.Keys.RemoteMasterKey, keys.Keys.RemoteMasterSalt, keys.Profile)
	if err != nil {
		t.Fatal(err)
	}

	rtpPkt, err := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: 4711, Timestamp: 1, SSRC: 0xcafe}, Payload: []byte("payload")}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	rtcpPkt, err := (&rtcp.PictureLossIndication{SenderSSRC: 0xcafe, MediaSSRC: 0xbeef}).Marshal()
	if err != nil {
		t.Fatal(err)
	}

	// Client to server.
	enc, err := clientTx.EncryptRTP(nil, rtpPkt, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.DecryptRTP(nil, enc)
	if err != nil || !bytes.Equal(got, rtpPkt) {
		t.Fatalf("server RTP %x %v", got, err)
	}
	if _, err := s.DecryptRTP(nil, enc); err == nil {
		t.Fatal("replayed RTP accepted")
	}
	enc, err = clientTx.EncryptRTCP(nil, rtcpPkt, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.DecryptRTCP(nil, enc); err != nil || !bytes.Equal(got, rtcpPkt) {
		t.Fatalf("server RTCP %x %v", got, err)
	}

	// Server to client.
	enc, err = s.EncryptRTP(nil, rtpPkt)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := clientRx.DecryptRTP(nil, enc, nil); err != nil || !bytes.Equal(got, rtpPkt) {
		t.Fatalf("client RTP %x %v", got, err)
	}
	enc, err = s.EncryptRTCP(nil, rtcpPkt)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := clientRx.DecryptRTCP(nil, enc, nil); err != nil || !bytes.Equal(got, rtcpPkt) {
		t.Fatalf("client RTCP %x %v", got, err)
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
