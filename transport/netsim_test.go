package transport_test

import (
	"context"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mengelbart/netsim"
	"github.com/mengelbart/netsim/delay"
	"github.com/mengelbart/netsim/ratelimit"
	"github.com/mengelbart/webrtc-go/internal/testpeer"
	"github.com/mengelbart/webrtc-go/transport"
)

// impairment is a netsim node that drops packets at random and marks ECT packets as CE, both switchable.
type impairment struct {
	lossPercent atomic.Int64
	markCE      atomic.Bool
}

func (n *impairment) Link(pw netsim.PacketWriter) netsim.PacketWriter {
	return netsim.PacketWriterFunc(func(b []byte, pi netsim.PacketInfo) (int, error) {
		if rand.Int64N(100) < n.lossPercent.Load() {
			return len(b), nil
		}
		if n.markCE.Load() && (pi.ECN == netsim.ECNECT0 || pi.ECN == netsim.ECNECT1) {
			pi.ECN = netsim.ECNCE
		}
		return pw.WritePacket(b, pi)
	})
}

func (n *impairment) Close() error { return nil }

// path is a 1 Mbit/s link with 10 ms delay and a 15 kB queue.
func path(imp *impairment) []netsim.Node {
	return []netsim.Node{
		imp,
		netsim.NewQueueNode(ratelimit.NewQueue(1_000_000, 1500, 15_000, false)),
		netsim.NewQueueNode(delay.NewQueue(10 * time.Millisecond)),
	}
}

// ecnRoundTrip connects a transport on server and a peer on client, then sends
// RTP both ways with ECT codepoints and checks that they arrive and that
// loss and the rate limit drop packets.
func ecnRoundTrip(t *testing.T, serverConn, clientConn net.PacketConn, imp *impairment) {
	t.Helper()
	mux, err := transport.NewMux(serverConn, transport.MuxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	if !mux.ECNSupported() {
		t.Skip("ECN is not supported on this platform")
	}
	s := newServer(t, transport.Config{Mux: mux})
	p := testpeer.NewOnConn(t, clientConn)
	connectPeer(t, s, p, transport.DTLSServer)

	const count = 300
	send := func(write func(seq uint16) error) {
		for i := range count {
			if err := write(uint16(i)); err != nil {
				t.Error(err)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	// Each packet is 1000 bytes, so 1 ms pacing is 8 Mbit/s into a 1 Mbit/s link.
	payload := string(make([]byte, 1000))

	t.Run("ECT survives", func(t *testing.T) {
		imp.lossPercent.Store(10)
		imp.markCE.Store(false)
		drain(s.rtp)
		drain(p.RTPECN)
		send(func(seq uint16) error {
			return p.WriteRTPECN(rtpPacket(t, 1, seq, payload), transport.ECNECT0)
		})
		got := collect(func() (transport.ECN, bool) {
			select {
			case pkt := <-s.rtp:
				return pkt.ECN, true
			case <-time.After(500 * time.Millisecond):
				return 0, false
			}
		})
		checkECN(t, "server", got, count, transport.ECNECT0)

		send(func(seq uint16) error {
			_, err := s.WriteRTP(rtpPacket(t, 2, seq, payload), transport.ECNECT1)
			return err
		})
		got = collect(func() (transport.ECN, bool) {
			select {
			case e := <-p.RTPECN:
				return e, true
			case <-time.After(500 * time.Millisecond):
				return 0, false
			}
		})
		checkECN(t, "client", got, count, transport.ECNECT1)
	})

	t.Run("CE marks", func(t *testing.T) {
		imp.lossPercent.Store(0)
		imp.markCE.Store(true)
		drain(s.rtp)
		for i := range 20 {
			if err := p.WriteRTPECN(rtpPacket(t, 1, uint16(1000+i), "ce"), transport.ECNECT0); err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond)
		}
		got := collect(func() (transport.ECN, bool) {
			select {
			case pkt := <-s.rtp:
				return pkt.ECN, true
			case <-time.After(500 * time.Millisecond):
				return 0, false
			}
		})
		if len(got) == 0 {
			t.Fatal("no packets received")
		}
		for _, e := range got {
			if e != transport.ECNCE {
				t.Fatalf("received ECN %v, want CE", e)
			}
		}
	})
}

func drain[T any](ch chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func collect(next func() (transport.ECN, bool)) []transport.ECN {
	var out []transport.ECN
	for {
		e, ok := next()
		if !ok {
			return out
		}
		out = append(out, e)
	}
}

func checkECN(t *testing.T, side string, got []transport.ECN, sent int, want transport.ECN) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("%s received no packets", side)
	}
	if len(got) >= sent {
		t.Fatalf("%s received %d of %d packets, loss and rate limit dropped none", side, len(got), sent)
	}
	for _, e := range got {
		if e != want {
			t.Fatalf("%s received ECN %v, want %v", side, e, want)
		}
	}
}

func TestNetsimECN(t *testing.T) {
	imp := &impairment{}
	n := netsim.NewNet(path(imp), path(&impairment{}))
	t.Cleanup(func() { _ = n.Close() })
	server, err := n.NIC(netsim.RightLocation, netip.MustParseAddr("10.0.0.2")).ListenPacket("udp", "10.0.0.2:5000")
	if err != nil {
		t.Fatal(err)
	}
	client, err := n.NIC(netsim.LeftLocation, netip.MustParseAddr("10.0.0.1")).ListenPacket("udp", "10.0.0.1:6000")
	if err != nil {
		t.Fatal(err)
	}
	ecnRoundTrip(t, server, client, imp)
}

func TestNetsimOOBConn(t *testing.T) {
	imp := &impairment{}
	n := netsim.NewNet(path(imp), path(&impairment{}))
	t.Cleanup(func() { _ = n.Close() })
	server, err := n.NIC(netsim.RightLocation, netip.MustParseAddr("10.0.0.2")).ListenPacket("udp", "10.0.0.2:5000")
	if err != nil {
		t.Fatal(err)
	}
	client, err := n.NIC(netsim.LeftLocation, netip.MustParseAddr("10.0.0.1")).ListenPacket("udp", "10.0.0.1:6000")
	if err != nil {
		t.Fatal(err)
	}
	ecnRoundTrip(t, netsim.NewOOBConn(server), netsim.NewOOBConn(client), imp)
}

func TestRealSocketECN(t *testing.T) {
	server, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	// Loopback has no loss or rate limit, so only the ECN codepoints are checked.
	mux, err := transport.NewMux(server, transport.MuxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	if !mux.ECNSupported() {
		t.Skip("ECN is not supported on this platform")
	}
	s := newServer(t, transport.Config{Mux: mux, IncludeLoopback: true})
	p := testpeer.NewOnConn(t, client)
	connectPeer(t, s, p, transport.DTLSServer)

	for i, ecn := range []transport.ECN{transport.ECNECT0, transport.ECNECT1, transport.ECNNotECT, transport.ECNECT0} {
		seq := uint16(i + 1)
		if err := p.WriteRTPECN(rtpPacket(t, 1, seq, "up"), ecn); err != nil {
			t.Fatal(err)
		}
		if got := recv(t, s.rtp); got.ECN != ecn {
			t.Fatalf("server received ECN %v, want %v", got.ECN, ecn)
		}
		if _, err := s.WriteRTP(rtpPacket(t, 2, seq, "down"), ecn); err != nil {
			t.Fatal(err)
		}
		recv(t, p.RTP)
		if got := recv(t, p.RTPECN); got != ecn {
			t.Fatalf("client received ECN %v, want %v", got, ecn)
		}
	}
}

func TestMuxLeavesConnOpen(t *testing.T) {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mux, err := transport.NewMux(conn, transport.MuxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := mux.Close(); err != nil {
		t.Fatal(err)
	}
	// The conn is still usable and has no stale read deadline.
	time.Sleep(50 * time.Millisecond)
	peer, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if _, err := peer.WriteTo([]byte("hi"), conn.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if n, _, err := conn.ReadFrom(make([]byte, 16)); err != nil || n != 2 {
		t.Fatalf("read after mux Close: n=%d err=%v", n, err)
	}
}

// connectPeer starts s against p and waits until both sides are connected.
// connectPeer starts s in role against p and waits until both sides are connected.
func connectPeer(t *testing.T, s *server, p *testpeer.Peer, role transport.DTLSRole) {
	t.Helper()
	if err := s.Start(p.Parameters(), role); err != nil {
		t.Fatal(err)
	}
	for _, c := range p.Parameters().Candidates {
		if err := s.AddRemoteCandidate(c); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	peerConnect := p.Connect
	if role == transport.DTLSClient {
		peerConnect = p.ConnectServer
	}
	if err := peerConnect(ctx, s.LocalParameters()); err != nil {
		t.Fatal(err)
	}
	s.awaitState(t, transport.StateConnected)
}
