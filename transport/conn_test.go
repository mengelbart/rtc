package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/rtc/internal/testpeer"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/stun/v5"
)

const timeout = 10 * time.Second

func newMux(t *testing.T) *transport.Mux {
	t.Helper()
	m, err := transport.ListenMux("127.0.0.1:0", transport.MuxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// server is a transport under test with its state changes and packets.
type server struct {
	*transport.Conn
	states    chan transport.State
	rtp, rtcp chan transport.Packet
}

func newServer(t *testing.T, cfg transport.Config) *server {
	t.Helper()
	cfg.IncludeLoopback = true
	tr, err := transport.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	s := &server{
		Conn:   tr,
		states: make(chan transport.State, 16),
		rtp:    make(chan transport.Packet, 64),
		rtcp:   make(chan transport.Packet, 64),
	}
	tr.OnStateChange(func(st transport.State) { s.states <- st })
	copyTo := func(ch chan transport.Packet) func(transport.Packet) {
		return func(p transport.Packet) {
			p.Data = bytes.Clone(p.Data)
			select {
			case ch <- p:
			default:
			}
		}
	}
	tr.OnRTP(copyTo(s.rtp))
	tr.OnRTCP(copyTo(s.rtcp))
	return s
}

// awaitState waits for want and fails on any other terminal state.
func (s *server) awaitState(t *testing.T, want transport.State) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case got := <-s.states:
			if got == want {
				return
			}
			if got == transport.StateFailed || got == transport.StateClosed {
				t.Fatalf("state %v while waiting for %v", got, want)
			}
		case <-deadline:
			t.Fatalf("timeout waiting for state %v", want)
		}
	}
}

// connect starts s in role against a new peer and waits until both sides are connected.
func connect(t *testing.T, s *server, role transport.DTLSRole) *testpeer.Peer {
	t.Helper()
	p := testpeer.New(t)
	connectPeer(t, s, p, role)
	return p
}

func rtpPacket(t *testing.T, ssrc uint32, seq uint16, payload string) []byte {
	t.Helper()
	b, err := (&rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: seq, SSRC: ssrc},
		Payload: []byte(payload),
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		t.Fatal("timeout waiting for packet")
	}
	var zero T
	return zero
}

func TestLocalParameters(t *testing.T) {
	cert, err := transport.GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	tr, err := transport.New(transport.Config{
		Mux:             newMux(t),
		Certificate:     cert,
		PublicAddrs:     []netip.Addr{netip.MustParseAddr("203.0.113.7")},
		IncludeLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	p := tr.LocalParameters()
	if p.ICEUfrag == "" || p.ICEPassword == "" || !p.ICELite {
		t.Fatalf("ICE parameters %+v", p)
	}
	if len(p.Fingerprints) != 1 || p.Fingerprints[0] != cert.Fingerprint() || p.Fingerprints[0].Algorithm != "sha-256" {
		t.Fatalf("fingerprints %+v, certificate %+v", p.Fingerprints, cert.Fingerprint())
	}
	if len(p.Candidates) == 0 {
		t.Fatal("no candidates")
	}
	for _, c := range p.Candidates {
		if !strings.Contains(c, " 203.0.113.7 ") || strings.HasPrefix(c, "candidate:") {
			t.Fatalf("candidate %q", c)
		}
	}
}

func TestMediaExchange(t *testing.T) {
	for _, role := range []transport.DTLSRole{transport.DTLSServer, transport.DTLSClient} {
		t.Run(role.String(), func(t *testing.T) { testMediaExchange(t, role) })
	}
}

func testMediaExchange(t *testing.T, role transport.DTLSRole) {
	s := newServer(t, transport.Config{Mux: newMux(t)})
	if _, err := s.WriteRTP(rtpPacket(t, 1, 1, "x"), transport.ECNNotECT); !errors.Is(err, transport.ErrNotConnected) {
		t.Fatalf("WriteRTP before Start: %v", err)
	}
	p := connect(t, s, role)

	before := time.Now()
	in := rtpPacket(t, 0xcafe, 4711, "from peer")
	if err := p.WriteRTP(in); err != nil {
		t.Fatal(err)
	}
	got := recv(t, s.rtp)
	if !bytes.Equal(got.Data, in) {
		t.Fatalf("server RTP %x, want %x", got.Data, in)
	}
	if got.Received.Before(before) || got.ECN != transport.ECNNotECT {
		t.Fatalf("received %v (sent after %v), ECN %v", got.Received, before, got.ECN)
	}

	pli, err := (&rtcp.PictureLossIndication{SenderSSRC: 1, MediaSSRC: 0xcafe}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.WriteRTCP(pli); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, s.rtcp); !bytes.Equal(got.Data, pli) {
		t.Fatalf("server RTCP %x", got.Data)
	}

	out := rtpPacket(t, 0xbeef, 1, "from server")
	before = time.Now()
	sent, err := s.WriteRTP(out, transport.ECNECT1)
	if err != nil {
		t.Fatal(err)
	}
	if sent.Before(before) {
		t.Fatalf("sent %v before write at %v", sent, before)
	}
	if got := recv(t, p.RTP); !bytes.Equal(got, out) {
		t.Fatalf("peer RTP %x", got)
	}
	if err := s.WriteRTCP(pli); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, p.RTCP); !bytes.Equal(got, pli) {
		t.Fatalf("peer RTCP %x", got)
	}
}

type pauseAfterHandshake struct {
	slog.Handler
	ready  chan struct{}
	resume chan struct{}
}

func (h pauseAfterHandshake) Handle(ctx context.Context, r slog.Record) error {
	// Hold the connection before it installs the SRTP context so the peer
	// can send packets that will take the queued receive path.
	if r.Message == "DTLS connected" {
		close(h.ready)
		<-h.resume
	}
	return h.Handler.Handle(ctx, r)
}

func TestReplyToQueuedMedia(t *testing.T) {
	h := pauseAfterHandshake{
		Handler: slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}),
		ready:   make(chan struct{}),
		resume:  make(chan struct{}),
	}
	resume := sync.OnceFunc(func() { close(h.resume) })
	defer resume()
	s := newServer(t, transport.Config{Mux: newMux(t), Logger: slog.New(h)})
	p := testpeer.New(t)
	rtpReply := rtpPacket(t, 2, 1, "reply")
	rtcpReply, err := (&rtcp.PictureLossIndication{SenderSSRC: 2, MediaSSRC: 1}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	rtpResult, rtcpResult := make(chan error, 1), make(chan error, 1)
	s.OnRTP(func(transport.Packet) {
		_, err := s.WriteRTP(rtpReply, transport.ECNNotECT)
		rtpResult <- err
	})
	s.OnRTCP(func(transport.Packet) { rtcpResult <- s.WriteRTCP(rtcpReply) })

	if err := s.Start(p.Parameters(), transport.DTLSServer); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	if err := p.Connect(ctx, s.LocalParameters()); err != nil {
		t.Fatal(err)
	}
	recv(t, h.ready)
	if err := p.WriteRTP(rtpPacket(t, 1, 1, "early")); err != nil {
		t.Fatal(err)
	}
	if err := p.WriteRTCP(rtcpReply); err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for s.PendingPackets() < 2 {
		select {
		case <-ctx.Done():
			t.Fatal("timeout waiting for queued media")
		case <-ticker.C:
		}
	}
	resume()

	if err := recv(t, rtpResult); err != nil {
		t.Fatalf("reply from queued RTP callback: %v", err)
	}
	if err := recv(t, rtcpResult); err != nil {
		t.Fatalf("reply from queued RTCP callback: %v", err)
	}
	if got := recv(t, p.RTP); !bytes.Equal(got, rtpReply) {
		t.Fatalf("peer RTP %x, want %x", got, rtpReply)
	}
	if got := recv(t, p.RTCP); !bytes.Equal(got, rtcpReply) {
		t.Fatalf("peer RTCP %x, want %x", got, rtcpReply)
	}
}

func TestSharedMux(t *testing.T) {
	mux := newMux(t)
	cert, err := transport.GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	a := newServer(t, transport.Config{Mux: mux, Certificate: cert})
	b := newServer(t, transport.Config{Mux: mux, Certificate: cert})
	pa, pb := connect(t, a, transport.DTLSServer), connect(t, b, transport.DTLSClient)
	if err := pa.WriteRTP(rtpPacket(t, 1, 1, "a")); err != nil {
		t.Fatal(err)
	}
	if err := pb.WriteRTP(rtpPacket(t, 2, 1, "b")); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, a.rtp); !bytes.HasSuffix(got.Data, []byte("a")) {
		t.Fatalf("a got %x", got.Data)
	}
	if got := recv(t, b.rtp); !bytes.HasSuffix(got.Data, []byte("b")) {
		t.Fatalf("b got %x", got.Data)
	}
}

func TestClose(t *testing.T) {
	mux := newMux(t)
	s := newServer(t, transport.Config{Mux: mux})
	p := connect(t, s, transport.DTLSServer)
	remote := p.Parameters().ICEUfrag
	if !bindingAnswered(t, mux, s.LocalParameters(), remote) {
		t.Fatal("no binding response before Close")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.awaitState(t, transport.StateClosed)
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if bindingAnswered(t, mux, s.LocalParameters(), remote) {
		t.Fatal("mux still answers for a closed transport")
	}
	if _, err := s.WriteRTP(rtpPacket(t, 1, 1, "x"), transport.ECNNotECT); !errors.Is(err, transport.ErrClosed) {
		t.Fatalf("WriteRTP after Close: %v", err)
	}
	if err := s.Start(p.Parameters(), transport.DTLSServer); !errors.Is(err, transport.ErrClosed) {
		t.Fatalf("Start after Close: %v", err)
	}
}

func TestPeerClose(t *testing.T) {
	for _, role := range []transport.DTLSRole{transport.DTLSServer, transport.DTLSClient} {
		t.Run(role.String(), func(t *testing.T) {
			s := newServer(t, transport.Config{Mux: newMux(t)})
			p := connect(t, s, role)
			if err := p.CloseDTLS(); err != nil {
				t.Fatal(err)
			}
			s.awaitState(t, transport.StateClosed)
		})
	}
}

func TestFingerprintMismatch(t *testing.T) {
	s := newServer(t, transport.Config{Mux: newMux(t)})
	p := testpeer.New(t)
	other, err := transport.GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	remote := p.Parameters()
	remote.Fingerprints = []transport.Fingerprint{other.Fingerprint()}
	if err := s.Start(remote, transport.DTLSServer); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = p.Connect(ctx, s.LocalParameters())
	s.awaitState(t, transport.StateConnecting)
	if got := recv(t, s.states); got != transport.StateFailed {
		t.Fatalf("state %v, want failed", got)
	}
}

func TestStartValidates(t *testing.T) {
	s := newServer(t, transport.Config{Mux: newMux(t)})
	p := testpeer.New(t)
	noFP := p.Parameters()
	noFP.Fingerprints = nil
	if err := s.Start(noFP, transport.DTLSServer); err == nil {
		t.Fatal("Start without fingerprint succeeded")
	}
	if err := s.Start(transport.Parameters{Fingerprints: p.Parameters().Fingerprints}, transport.DTLSServer); err == nil {
		t.Fatal("Start without ICE credentials succeeded")
	}
	if err := s.Start(p.Parameters(), transport.DTLSRole(7)); err == nil {
		t.Fatal("Start with invalid role succeeded")
	}
	if err := s.Start(p.Parameters(), transport.DTLSServer); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(p.Parameters(), transport.DTLSServer); err == nil {
		t.Fatal("second Start succeeded")
	}
}

// bindingAnswered sends a STUN binding request for local from a new socket and
// reports whether the mux answers it.
func bindingAnswered(t *testing.T, mux *transport.Mux, local transport.Parameters, remoteUfrag string) bool {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req, err := stun.Build(stun.TransactionID, stun.BindingRequest,
		stun.NewUsername(local.ICEUfrag+":"+remoteUfrag),
		stun.RawAttribute{Type: stun.AttrPriority, Value: []byte{0x6e, 0x7f, 0x00, 0xff}},
		stun.RawAttribute{Type: stun.AttrICEControlling, Value: make([]byte, 8)},
		stun.NewShortTermIntegrity(local.ICEPassword),
		stun.Fingerprint,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WriteTo(req.Raw, mux.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1500)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			return false
		}
		var res stun.Message
		res.Raw = buf[:n]
		if res.Decode() == nil && res.TransactionID == req.TransactionID {
			return res.Type == stun.BindingSuccess
		}
	}
}
