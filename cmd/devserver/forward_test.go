package main

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mengelbart/rtc/internal/demux"
	"github.com/mengelbart/rtc/jsep"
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

// browserAnswer answers a subscribe offer like a browser would, accepting RTX and transport-cc
// only if full is set.
func browserAnswer(t *testing.T, offerSDP, ufrag, pwd, fp string, full bool) string {
	t.Helper()
	d, err := jsep.Parse(offerSDP)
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
		codecs := m.Codecs
		if !full {
			codecs = codecs[:1]
		}
		var pts []string
		for _, c := range codecs {
			pts = append(pts, strconv.Itoa(int(c.PayloadType)))
		}
		line("m=%s 9 UDP/TLS/RTP/SAVPF %s", m.Kind, strings.Join(pts, " "))
		line("c=IN IP4 0.0.0.0")
		line("a=mid:%s", m.Mid)
		line("a=ice-ufrag:%s", ufrag)
		line("a=ice-pwd:%s", pwd)
		line("a=fingerprint:%s", fp)
		line("a=setup:active")
		if m.Direction == jsep.DirectionSendOnly {
			line("a=recvonly")
		} else {
			line("a=inactive")
		}
		line("a=rtcp-mux")
		if full {
			for _, e := range m.HeaderExtensions {
				line("a=extmap:%d %s", e.ID, e.URI)
			}
		}
		for _, c := range codecs {
			if c.Channels > 0 {
				line("a=rtpmap:%d %s/%d/%d", c.PayloadType, c.Name, c.ClockRate, c.Channels)
			} else {
				line("a=rtpmap:%d %s/%d", c.PayloadType, c.Name, c.ClockRate)
			}
		}
	}
	return b.String()
}

// receiveMessage returns the next message of p, which must have type typ.
func receiveMessage(t *testing.T, p *fakePeer, typ string) Message {
	t.Helper()
	select {
	case m := <-p.msgs:
		if m.Type != typ {
			t.Fatalf("%s got %+v, want %s", p.id, m, typ)
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatalf("%s got no %s", p.id, typ)
	}
	return Message{}
}

// singleStreamOffer is chromeLikeOffer without simulcast, sending VP8 as payload type 100.
func singleStreamOffer() string {
	o := strings.ReplaceAll(chromeLikeOffer, "96", "100")
	for _, l := range []string{"a=rid:q send\r\n", "a=rid:h send\r\n", "a=rid:f send\r\n", "a=simulcast:send q;h;f\r\n"} {
		o = strings.ReplaceAll(o, l, "")
	}
	return o
}

func TestForward(t *testing.T) {
	h, _ := newTestSFU(t)
	a, b := newFakePeer("a"), newFakePeer("b")
	defer h.Disconnect(a)
	defer h.Disconnect(b)

	aCert, aFP := newBrowserCert(t)
	_, bFP := newBrowserCert(t)
	subCert, subFP := newBrowserCert(t)

	aClient := newTestClient(t)
	answer := publish(t, h, a, aClient.offerFrom(t, singleStreamOffer(), aFP), aClient)
	bClient := newTestClient(t)
	publish(t, h, b, bClient.offerFrom(t, singleStreamOffer(), bFP), bClient)

	// Each client is offered the tracks of the other.
	receiveMessage(t, a, TypeSubscribeOffer)
	subOffer := receiveMessage(t, b, TypeSubscribeOffer).SDP
	so, err := jsep.Parse(subOffer)
	if err != nil {
		t.Fatal(err)
	}
	video, ok := so.Section("1")
	if !ok || video.Kind != jsep.KindVideo || len(video.SSRCs) != 2 || video.MSID[0] != "a" {
		t.Fatalf("subscribe offer video section %+v", video)
	}
	outSSRC := video.SSRCs[0].SSRC

	subClient := newTestClient(t)
	ufrag, pwd, err := subClient.agent.GetLocalUserCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Handle(b, Message{Type: TypeSubscribeAnswer, SDP: browserAnswer(t, subOffer, ufrag, pwd, subFP, false)}); err != nil {
		t.Fatal(err)
	}

	pub := connectBrowser(t, aClient.dial(t, answer), aCert)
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
		_, hdr, err := r.ReadRTP(buf)
		rtpGot <- result{hdr: hdr, err: err}
	}()
	plis := make(chan uint32, 16)
	go func() {
		r, _, err := pub.rtcp.AcceptStream()
		if err != nil {
			return
		}
		buf := make([]byte, 1500)
		for {
			n, err := r.Read(buf)
			if err != nil {
				return
			}
			pkts, _ := rtcp.Unmarshal(buf[:n])
			for _, p := range pkts {
				if p, ok := p.(*rtcp.PictureLossIndication); ok {
					select {
					case plis <- p.MediaSSRC:
					default:
					}
				}
			}
		}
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
			// Forwarding starts at a keyframe.
			if _, err := w.WriteRTP(hdr, []byte{0x10, 0x00}); err != nil {
				t.Fatal(err)
			}
			if gotRTP {
				_, _ = subRTCP.Write(pli)
			}
		case r := <-rtpGot:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.hdr.SSRC != outSSRC || r.hdr.PayloadType != outVideoPT || r.hdr.Extension {
				t.Fatalf("subscriber got header %+v", r.hdr)
			}
			gotRTP = true
		case ssrc := <-plis:
			if ssrc != 0x1234 {
				t.Fatalf("PLI for %#x", ssrc)
			}
			gotPLI = gotRTP
		case <-deadline:
			t.Fatalf("timeout, rtp=%v pli=%v", gotRTP, gotPLI)
		}
	}
}

// TestRenegotiation checks that offers are serialized and that a leaving publisher turns its
// sections inactive.
func TestRenegotiation(t *testing.T) {
	h, _ := newTestSFU(t)
	peers := []*fakePeer{newFakePeer("a"), newFakePeer("b"), newFakePeer("c")}
	for _, p := range peers {
		defer h.Disconnect(p)
	}
	a, b, c := peers[0], peers[1], peers[2]
	join := func(p *fakePeer) {
		client := newTestClient(t)
		publish(t, h, p, client.offer(t, ""), client)
	}
	answer := func(offer string) {
		t.Helper()
		if err := h.Handle(a, Message{Type: TypeSubscribeAnswer, SDP: browserAnswer(t, offer, "ufrag", "passwordpasswordpassword", "sha-256 AB:CD", true)}); err != nil {
			t.Fatal(err)
		}
	}
	sections := func(offer string, want ...jsep.Direction) {
		t.Helper()
		d, err := jsep.Parse(offer)
		if err != nil {
			t.Fatal(err)
		}
		var got []jsep.Direction
		for _, s := range d.Sections {
			got = append(got, s.Direction)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("directions %v, want %v", got, want)
		}
	}
	const send, off = jsep.DirectionSendOnly, jsep.DirectionInactive

	join(a)
	join(b)
	first := receiveMessage(t, a, TypeSubscribeOffer).SDP
	sections(first, send, send)

	// c joins while the offer to a is in flight.
	join(c)
	select {
	case m := <-a.msgs:
		t.Fatalf("second offer in flight: %+v", m)
	default:
	}
	answer(first)
	second := receiveMessage(t, a, TypeSubscribeOffer).SDP
	sections(second, send, send, send, send)
	answer(second)

	h.Disconnect(b)
	third := receiveMessage(t, a, TypeSubscribeOffer).SDP
	sections(third, off, off, send, send)
	answer(third)
}

// TestAnswerKeepsCCFB checks that a later answer cannot add sections without CCFB, but can stop
// receiving altogether.
func TestAnswerKeepsCCFB(t *testing.T) {
	h, _ := newTestSFU(t)
	a, b, c := newFakePeer("a"), newFakePeer("b"), newFakePeer("c")
	for _, p := range []*fakePeer{a, b, c} {
		defer h.Disconnect(p)
	}
	join := func(p *fakePeer) {
		client := newTestClient(t)
		publish(t, h, p, client.offer(t, ""), client)
	}
	answer := func(ccfbSections int) error {
		t.Helper()
		offer := receiveMessage(t, a, TypeSubscribeOffer).SDP
		sdp := browserAnswer(t, offer, "ufrag", "passwordpasswordpassword", "sha-256 AB:CD", true)
		return h.Handle(a, Message{Type: TypeSubscribeAnswer, SDP: withCCFB(sdp, ccfbSections)})
	}
	join(a)
	join(b)
	if err := answer(2); err != nil {
		t.Fatal(err)
	}
	h.Disconnect(b)
	if err := answer(0); err != nil {
		t.Fatalf("answer without received media: %v", err)
	}
	join(c)
	if err := answer(2); err == nil {
		t.Fatal("accepted new sections without CCFB")
	}
}

func TestReceiveSimulcast(t *testing.T) {
	o, err := parseOffer(ridOffer())
	if err != nil {
		t.Fatal(err)
	}
	p := newPublisher("a", slog.New(slog.DiscardHandler), o)
	pkt := func(ssrc uint32, pt uint8, rid string, ext uint8) *rtp.Packet {
		h := rtp.Header{Version: 2, SSRC: ssrc, PayloadType: pt}
		if rid != "" {
			h.SetExtension(4, []byte("1"))
			h.SetExtension(ext, []byte(rid))
		}
		return &rtp.Packet{Header: h, Payload: []byte{0, 7, 1}}
	}
	for ssrc, rid := range map[uint32]string{1: "q", 2: "h", 3: "f"} {
		track, got, _, ok := p.receive(pkt(ssrc, 96, rid, 10), 100, time.Now())
		if !ok || track.mid != "1" || got != rid {
			t.Fatalf("ssrc %d: %q %v", ssrc, got, ok)
		}
	}
	// Later packets without extensions resolve from the learned SSRC.
	later := pkt(2, 96, "", 0)
	later.SequenceNumber = 3
	if _, rid, _, ok := p.receive(later, 100, time.Now()); !ok || rid != "h" {
		t.Errorf("learned stream %q %v", rid, ok)
	}
	// A retransmission is returned once, as the original packet of its layer.
	rtx := pkt(4, 97, "h", 11)
	rtx.Payload = []byte{0, 1, 9}
	_, rid, out, ok := p.receive(rtx.Clone(), 100, time.Now())
	if !ok || rid != "h" || out.SSRC != 2 || out.PayloadType != 96 || out.SequenceNumber != 1 || len(out.Payload) != 1 {
		t.Errorf("recovered packet %q %v %+v", rid, ok, out)
	}
	if _, rid, out, ok := p.receive(rtx, 100, time.Now()); ok {
		t.Errorf("duplicate accepted: %q %+v", rid, out)
	}
	if _, _, _, ok := p.receive(pkt(99, 96, "", 0), 100, time.Now()); ok {
		t.Error("unattributed stream resolved")
	}
}

// ridOffer is chromeLikeOffer with the rid extensions.
func ridOffer() string {
	return strings.Replace(chromeLikeOffer, "a=mid:1\r\na=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid\r\n",
		"a=mid:1\r\na=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid\r\n"+
			"a=extmap:10 "+jsep.ExtRID+"\r\na=extmap:11 "+jsep.ExtRepairedRID+"\r\n", 1)
}
