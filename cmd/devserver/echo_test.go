package main

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mengelbart/webrtc-go/internal/demux"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/fingerprint"
	"github.com/pion/dtls/v4/pkg/crypto/selfsign"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
)

// browserConn is the client end of one DTLS-SRTP connection.
type browserConn struct {
	rtp  *srtp.SessionSRTP
	rtcp *srtp.SessionSRTCP
}

func newBrowserCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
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
	return cert, "sha-256 " + fp
}

// connectBrowser runs the DTLS client handshake over conn and opens the SRTP and SRTCP sessions.
func connectBrowser(t *testing.T, conn net.Conn, cert tls.Certificate) *browserConn {
	t.Helper()
	dm := demux.New(conn, demux.KindDTLS, demux.KindRTP, demux.KindRTCP)
	t.Cleanup(func() { _ = dm.Close() })
	ep := dm.Endpoint(demux.KindDTLS)
	dc, err := dtls.Client(ep, ep.RemoteAddr(),
		dtls.WithCertificates(cert),
		dtls.WithSRTPProtectionProfiles(dtls.SRTP_AEAD_AES_128_GCM, dtls.SRTP_AES128_CM_HMAC_SHA1_80),
		dtls.WithInsecureSkipVerify(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := dc.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	profile, _ := dc.SelectedSRTPProtectionProfile()
	state, _ := dc.ConnectionState()
	newCfg := func() *srtp.Config {
		cfg := &srtp.Config{Profile: srtp.ProtectionProfile(profile)}
		if err := cfg.ExtractSessionKeysFromDTLS(&state, true); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	b := &browserConn{}
	if b.rtp, err = srtp.NewSessionSRTP(dm.Endpoint(demux.KindRTP), newCfg()); err != nil {
		t.Fatal(err)
	}
	if b.rtcp, err = srtp.NewSessionSRTCP(dm.Endpoint(demux.KindRTCP), newCfg()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.rtp.Close(); _ = b.rtcp.Close() })
	return b
}

// subscribeAnswer answers the server's subscribe offer like a browser would.
func subscribeAnswer(t *testing.T, offerSDP string, c *testClient, fp string) string {
	t.Helper()
	d, err := jsep.Parse(offerSDP)
	if err != nil {
		t.Fatal(err)
	}
	ufrag, pwd, err := c.agent.GetLocalUserCredentials()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\r\n", args...) }
	line("v=0")
	line("o=- 1 2 IN IP4 127.0.0.1")
	line("s=-")
	line("t=0 0")
	line("a=group:BUNDLE %s", strings.Join(d.Bundle[0], " "))
	for _, m := range d.Sections {
		pt := m.Codecs[0].PayloadType
		line("m=%s 9 UDP/TLS/RTP/SAVPF %d", m.Kind, pt)
		line("c=IN IP4 0.0.0.0")
		line("a=mid:%s", m.Mid)
		line("a=ice-ufrag:%s", ufrag)
		line("a=ice-pwd:%s", pwd)
		line("a=fingerprint:%s", fp)
		line("a=setup:active")
		line("a=recvonly")
		line("a=rtcp-mux")
		if c := m.Codecs[0]; c.Channels > 0 {
			line("a=rtpmap:%d %s/%d/%d", pt, c.Name, c.ClockRate, c.Channels)
		} else {
			line("a=rtpmap:%d %s/%d", pt, c.Name, c.ClockRate)
		}
	}
	return b.String()
}

func TestSpikeEcho(t *testing.T) {
	h := newTestSpikeHandler(t)
	p := &fakePeer{msgs: make(chan Message, 4)}
	defer h.Disconnect(p)

	pubCert, pubFP := newBrowserCert(t)
	subCert, subFP := newBrowserCert(t)

	// The publisher sends a single VP8 stream as payload type 100, the subscriber offer uses 96.
	pubClient := newTestClient(t)
	tmpl := strings.ReplaceAll(chromeLikeOffer, "96", "100")
	for _, l := range []string{"a=rid:q send\r\n", "a=rid:h send\r\n", "a=rid:f send\r\n", "a=simulcast:send q;h;f\r\n"} {
		tmpl = strings.ReplaceAll(tmpl, l, "")
	}
	answer := publish(t, h, p, pubClient.offerFrom(t, tmpl, pubFP), pubClient)

	var subOffer string
	select {
	case m := <-p.msgs:
		if m.Type != TypeSubscribeOffer {
			t.Fatalf("got %+v", m)
		}
		subOffer = m.SDP
	case <-time.After(5 * time.Second):
		t.Fatal("no subscribe offer")
	}
	so, err := jsep.Parse(subOffer)
	if err != nil {
		t.Fatal(err)
	}
	video, ok := so.Section("1")
	if !ok || video.Kind != jsep.KindVideo || len(video.SSRCs) == 0 {
		t.Fatalf("subscribe offer video section %+v", video)
	}
	outSSRC := video.SSRCs[0].SSRC

	subClient := newTestClient(t)
	if err := h.Handle(p, Message{Type: TypeSubscribeAnswer, SDP: subscribeAnswer(t, subOffer, subClient, subFP)}); err != nil {
		t.Fatal(err)
	}

	pub := connectBrowser(t, pubClient.dial(t, answer), pubCert)
	sub := connectBrowser(t, subClient.dial(t, subOffer), subCert)

	w, err := pub.rtp.OpenWriteStream()
	if err != nil {
		t.Fatal(err)
	}
	subRTCP, err := sub.rtcp.OpenWriteStream()
	if err != nil {
		t.Fatal(err)
	}
	pli, err := (&rtcp.PictureLossIndication{SenderSSRC: 7, MediaSSRC: outSSRC}).Marshal()
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		hdr *rtp.Header
		n   int
		err error
	}
	rtpGot := make(chan result, 1)
	go func() {
		r, _, err := sub.rtp.AcceptStream()
		if err != nil {
			rtpGot <- result{err: err}
			return
		}
		buf := make([]byte, 1500)
		n, hdr, err := r.ReadRTP(buf)
		rtpGot <- result{hdr: hdr, n: n, err: err}
	}()
	pliGot := make(chan []rtcp.Packet, 1)
	go func() {
		r, _, err := pub.rtcp.AcceptStream()
		if err != nil {
			return
		}
		buf := make([]byte, 1500)
		n, err := r.Read(buf)
		if err != nil {
			return
		}
		pkts, _ := rtcp.Unmarshal(buf[:n])
		pliGot <- pkts
	}()

	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var gotRTP, gotPLI bool
	seq := uint16(100)
	for !gotRTP || !gotPLI {
		select {
		case <-tick.C:
			hdr := &rtp.Header{Version: 2, PayloadType: 100, SequenceNumber: seq, Timestamp: 9000, SSRC: 0x1234}
			hdr.SetExtension(4, []byte("1"))
			seq++
			if _, err := w.WriteRTP(hdr, []byte("payload")); err != nil {
				t.Fatal(err)
			}
			if !gotPLI {
				_, _ = subRTCP.Write(pli)
			}
		case r := <-rtpGot:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.hdr.SSRC != outSSRC || r.hdr.PayloadType != 96 || r.hdr.Extension {
				t.Fatalf("subscriber got header %+v", r.hdr)
			}
			gotRTP = true
		case pkts := <-pliGot:
			if len(pkts) != 1 {
				t.Fatalf("publisher got %v", pkts)
			}
			pl, ok := pkts[0].(*rtcp.PictureLossIndication)
			if !ok || pl.MediaSSRC != 0x1234 {
				t.Fatalf("publisher got %#v", pkts[0])
			}
			gotPLI = true
		case <-deadline:
			t.Fatalf("timeout, rtp=%v pli=%v", gotRTP, gotPLI)
		}
	}
}

func TestLookupSimulcast(t *testing.T) {
	raw := strings.Replace(chromeLikeOffer, "a=mid:1\r\na=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid\r\n",
		"a=mid:1\r\na=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid\r\na=extmap:10 urn:ietf:params:rtp-hdrext:sdes:rtp-stream-id\r\n", 1)
	o, err := parseOffer(raw)
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(newTestSpikeHandler(t), slog.New(slog.NewTextHandler(io.Discard, nil)), o)
	pkt := func(ssrc uint32, rid string) *rtp.Header {
		h := &rtp.Header{Version: 2, SSRC: ssrc}
		h.SetExtension(4, []byte("1"))
		if rid != "" {
			h.SetExtension(10, []byte(rid))
		}
		return h
	}
	for ssrc, rid := range map[uint32]string{1: "q", 2: "h", 3: "f"} {
		s, ok := c.lookup(pkt(ssrc, rid))
		if !ok || s.track.mid != "1" || s.rid != rid {
			t.Fatalf("ssrc %d: %+v %v", ssrc, s, ok)
		}
	}
	// Later packets without extensions resolve from the learned SSRC.
	if s, ok := c.lookup(&rtp.Header{SSRC: 3}); !ok || s.rid != "f" {
		t.Errorf("learned stream %+v %v", s, ok)
	}
	if got := c.tracks[1].forwarded(); got != 1 {
		t.Errorf("forwarded ssrc %d, want 1", got)
	}
	if _, ok := c.lookup(&rtp.Header{SSRC: 99}); ok {
		t.Error("unattributed stream resolved")
	}
}
