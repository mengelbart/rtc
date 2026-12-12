package main

import (
	"context"
	"crypto"
	"crypto/x509"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mengelbart/webrtc-go/internal/demux"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/fingerprint"
	"github.com/pion/dtls/v4/pkg/crypto/selfsign"
	pice "github.com/pion/ice/v5"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/srtp/v3"
)

type fakePeer struct {
	id   string
	msgs chan Message
}

func newFakePeer(id string) *fakePeer { return &fakePeer{id: id, msgs: make(chan Message, 16)} }

func (p *fakePeer) ID() string { return p.id }

func (p *fakePeer) Send(m Message) error {
	p.msgs <- m
	return nil
}

// testClient plays the browser side of a publish connection with a full ICE agent.
type testClient struct {
	agent *pice.Agent
	cands []pice.Candidate
}

func newTestClient(t *testing.T) *testClient {
	t.Helper()
	a, err := pice.NewAgent(pice.WithIncludeLoopback(), pice.WithMulticastDNSMode(pice.MulticastDNSModeDisabled))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	c := &testClient{agent: a}
	done := make(chan struct{})
	if err := a.OnCandidate(func(cand pice.Candidate) {
		if cand == nil {
			close(done)
			return
		}
		c.cands = append(c.cands, cand)
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Gather(
		pice.WithCandidateTypes([]pice.CandidateType{pice.CandidateTypeHost}),
		pice.WithNetworkTypes([]pice.NetworkType{pice.NetworkTypeUDP4}),
	); err != nil {
		t.Fatal(err)
	}
	<-done
	return c
}

// offer returns chromeLikeOffer with the client's ICE credentials and fingerprint.
func (c *testClient) offer(t *testing.T, fingerprint string) string {
	t.Helper()
	return c.offerFrom(t, chromeLikeOffer, fingerprint)
}

// offerFrom returns template with the client's ICE credentials and fingerprint.
func (c *testClient) offerFrom(t *testing.T, template, fingerprint string) string {
	t.Helper()
	ufrag, pwd, err := c.agent.GetLocalUserCredentials()
	if err != nil {
		t.Fatal(err)
	}
	o := strings.ReplaceAll(template, "a=ice-ufrag:remU", "a=ice-ufrag:"+ufrag)
	o = strings.ReplaceAll(o, "a=ice-pwd:remotepasswordremotepassword", "a=ice-pwd:"+pwd)
	if fingerprint != "" {
		o = strings.ReplaceAll(o, "a=fingerprint:sha-256 11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00", "a=fingerprint:"+fingerprint)
	}
	return o
}

// dial connects to the ICE-lite server described by answer.
func (c *testClient) dial(t *testing.T, answer string) net.Conn {
	t.Helper()
	var s sdp.SessionDescription
	if err := s.UnmarshalString(answer); err != nil {
		t.Fatal(err)
	}
	md := s.MediaDescriptions[0]
	ufrag, _ := md.Attribute("ice-ufrag")
	pwd, _ := md.Attribute("ice-pwd")
	for _, a := range md.Attributes {
		if a.Key != "candidate" {
			continue
		}
		cand, err := pice.UnmarshalCandidate(a.Value)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.agent.AddRemoteCandidate(cand); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.agent.SetRemoteICELite(true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := c.agent.Dial(ctx, ufrag, pwd)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func newTestSFU(t *testing.T) (*sfu, transport.Config) {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	mux, err := transport.ListenMux("127.0.0.1:0", transport.MuxConfig{Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	cert, err := transport.GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	cfg := transport.Config{Mux: mux, Certificate: cert, IncludeLoopback: true}
	return newSFU(log, newTransport(cfg), newController("copa")), cfg
}

// publish sends the client's offer to h and returns the answer.
func publish(t *testing.T, h *sfu, p *fakePeer, offer string, client *testClient) string {
	t.Helper()
	if err := h.Handle(p, Message{Type: TypePublishOffer, SDP: offer}); err != nil {
		t.Fatal(err)
	}
	for _, c := range client.cands {
		if err := h.Handle(p, Message{Type: TypeCandidate, Target: TargetPublish, Candidate: &ICECandidate{Candidate: "candidate:" + c.Marshal()}}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case m := <-p.msgs:
		if m.Type != TypePublishAnswer {
			t.Fatalf("got %+v", m)
		}
		return m.SDP
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	return ""
}

func TestPublishICE(t *testing.T) {
	h, _ := newTestSFU(t)
	p := newFakePeer("a")
	defer h.Disconnect(p)
	client := newTestClient(t)

	answer := publish(t, h, p, client.offer(t, ""), client)
	if !strings.Contains(answer, "a=ice-lite") {
		t.Fatalf("answer is not ice-lite:\n%s", answer)
	}
	client.dial(t, answer)
}

func TestPublishMedia(t *testing.T) {
	h, tcfg := newTestSFU(t)
	got := make(chan rtp.Header, 16)
	h.onRTP = func(hdr *rtp.Header, _ int) {
		select {
		case got <- *hdr:
		default:
		}
	}
	p := newFakePeer("a")
	defer h.Disconnect(p)

	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprint.Fingerprint(leaf, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}

	client := newTestClient(t)
	answer := publish(t, h, p, client.offer(t, "sha-256 "+fp), client)
	if !strings.Contains(answer, "a=fingerprint:"+tcfg.Certificate.Fingerprint().String()+"\r\n") {
		t.Fatalf("answer lacks server fingerprint:\n%s", answer)
	}
	conn := client.dial(t, answer)

	dm := demux.New(conn, demux.KindDTLS, demux.KindRTP, demux.KindRTCP)
	defer dm.Close()
	ep := dm.Endpoint(demux.KindDTLS)
	dc, err := dtls.Client(ep, ep.RemoteAddr(),
		dtls.WithCertificates(cert),
		dtls.WithSRTPProtectionProfiles(dtls.SRTP_AEAD_AES_128_GCM, dtls.SRTP_AES128_CM_HMAC_SHA1_80),
		dtls.WithInsecureSkipVerify(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := dc.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	profile, _ := dc.SelectedSRTPProtectionProfile()
	state, _ := dc.ConnectionState()
	cfg := &srtp.Config{Profile: srtp.ProtectionProfile(profile)}
	if err := cfg.ExtractSessionKeysFromDTLS(&state, true); err != nil {
		t.Fatal(err)
	}
	sess, err := srtp.NewSessionSRTP(dm.Endpoint(demux.KindRTP), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	w, err := sess.OpenWriteStream()
	if err != nil {
		t.Fatal(err)
	}
	for seq := uint16(100); seq < 105; seq++ {
		hdr := &rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: seq, Timestamp: 9000, SSRC: 0x1234}
		if _, err := w.WriteRTP(hdr, make([]byte, 200)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case hdr := <-got:
		if hdr.SSRC != 0x1234 || hdr.PayloadType != 96 || hdr.SequenceNumber != 100 {
			t.Fatalf("got header %+v", hdr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server decrypted no RTP")
	}
}
