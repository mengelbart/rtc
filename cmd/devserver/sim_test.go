package main

import (
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/netsim"
	"github.com/mengelbart/netsim/delay"
	"github.com/mengelbart/netsim/ratelimit"
	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/media/feedback"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// simTransport is an unencrypted transportConn over a netsim connection.
type simTransport struct {
	conn   *netsim.PacketConn
	remote net.Addr

	mu      sync.Mutex
	onState func(transport.State)
	onRTP   func(transport.Packet)
	onRTCP  func(transport.Packet)
}

func (s *simTransport) LocalParameters() transport.Parameters { return testParams }

func (s *simTransport) Start(transport.Parameters, transport.DTLSRole) error {
	s.mu.Lock()
	h := s.onState
	s.mu.Unlock()
	h(transport.StateConnected)
	go s.read()
	return nil
}

func (s *simTransport) read() {
	buf := make([]byte, 1500)
	for {
		n, _, err := s.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		s.mu.Lock()
		h := s.onRTP
		if isRTCP(buf[:n]) {
			h = s.onRTCP
		}
		s.mu.Unlock()
		if h != nil {
			h(transport.Packet{Data: buf[:n], Received: time.Now()})
		}
	}
}

func isRTCP(b []byte) bool { return len(b) > 1 && b[1] >= 192 && b[1] <= 223 }

func (s *simTransport) AddRemoteCandidate(string) error { return nil }

func (s *simTransport) OnStateChange(h func(transport.State)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onState = h
}

func (s *simTransport) OnRTP(h func(transport.Packet)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onRTP = h
}

func (s *simTransport) OnRTCP(h func(transport.Packet)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onRTCP = h
}

func (s *simTransport) WriteRTP(b []byte, _ transport.ECN) (time.Time, error) {
	_, err := s.conn.WriteTo(b, s.remote)
	return time.Now(), err
}

func (s *simTransport) WriteRTCP(b []byte) error {
	_, err := s.conn.WriteTo(b, s.remote)
	return err
}

func (s *simTransport) Close() error { return s.conn.Close() }

// simLink returns a server transport and the client's end of a link with the given capacity
// towards the client and the given one-way delay.
func simLink(t *testing.T, capacity float64, oneWayDelay time.Duration) (*simTransport, *netsim.PacketConn, net.Addr, *netsim.Net) {
	t.Helper()
	link := func(rate float64) []netsim.Node {
		return []netsim.Node{
			netsim.NewQueueNode(ratelimit.NewQueue(rate, 1500, int(rate/8/10), false)), // 100 ms queue
			netsim.NewQueueNode(delay.NewQueue(oneWayDelay)),
		}
	}
	n := netsim.NewNet(link(capacity), link(10_000_000))
	listen := func(nic *netsim.NIC, addr string) *netsim.PacketConn {
		c, err := nic.ListenPacket("udp", addr)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	server := listen(n.NIC(netsim.LeftLocation, netip.MustParseAddr("10.0.0.1")), "10.0.0.1:6000")
	client := listen(n.NIC(netsim.RightLocation, netip.MustParseAddr("10.0.0.2")), "10.0.0.2:5000")
	return &simTransport{conn: server, remote: client.LocalAddr()}, client, server.LocalAddr(), n
}

// simLayers are the rids and bitrates of the published simulcast layers.
var simLayers = []struct {
	rid     string
	bitrate int
}{{"q", 150_000}, {"h", 500_000}, {"f", 1_500_000}}

const simPacketSize = 1000

// simPublish sends the simulcast layers on conn until done, with a keyframe after every PLI.
func simPublish(conn *netsim.PacketConn, server net.Addr, done <-chan struct{}, wg *sync.WaitGroup) {
	var keyframe [3]atomic.Bool
	wg.Go(func() {
		buf := make([]byte, 1500)
		for {
			n, _, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			pkts, err := rtcp.Unmarshal(buf[:n])
			if err != nil {
				continue
			}
			for _, p := range pkts {
				if p, ok := p.(*rtcp.PictureLossIndication); ok {
					keyframe[p.MediaSSRC-1].Store(true)
				}
			}
		}
	})
	for i, l := range simLayers {
		keyframe[i].Store(true)
		wg.Go(func() {
			tick := time.NewTicker(time.Second * simPacketSize * 8 / time.Duration(l.bitrate))
			defer tick.Stop()
			for seq := uint16(0); ; seq++ {
				select {
				case <-done:
					return
				case <-tick.C:
				}
				// A VP8 payload descriptor starting a partition, then the frame header and the layer.
				payload := make([]byte, simPacketSize-20)
				payload[0], payload[1], payload[2] = 0x10, 0x01, byte(i)
				if keyframe[i].Swap(false) {
					payload[1] = 0x00
				}
				pkt := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SSRC: uint32(i + 1), SequenceNumber: seq, Timestamp: uint32(time.Now().UnixMilli() * 90)}, Payload: payload}
				_ = pkt.SetExtension(4, []byte("1"))
				_ = pkt.SetExtension(10, []byte(l.rid))
				b, err := pkt.Marshal()
				if err != nil {
					return
				}
				_, _ = conn.WriteTo(b, server)
			}
		})
	}
}

// simReceived is what one subscriber got of the video track.
type simReceived struct {
	// packets counts media packets per layer in the second half of the run.
	packets [3]int
	// switches counts layer changes and badSwitches those not starting with a keyframe.
	switches, badSwitches int
}

// simSubscribe receives on conn, returns transport-cc reports every interval and counts the layers until conn closes.
func simSubscribe(t *testing.T, conn *netsim.PacketConn, server net.Addr, interval time.Duration, half time.Time, got *simReceived) {
	rec, err := feedback.New(feedback.Config{ExtensionID: outTransportCC, Interval: interval})
	if err != nil {
		t.Error(err)
		return
	}
	buf := make([]byte, 1500)
	layer, last := -1, uint16(0)
	for {
		_ = conn.SetReadDeadline(rec.Next())
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
				return
			}
		} else if !isRTCP(buf[:n]) {
			_ = rec.Record(buf[:n], time.Now(), 0)
			var pkt rtp.Packet
			if err := pkt.Unmarshal(buf[:n]); err != nil {
				t.Error(err)
			} else if pkt.PayloadType == outVideoPT && len(pkt.Payload) > 2 {
				if l := int(pkt.Payload[2]); l != layer {
					// Only the packet following the previous one is known to be the first of the layer.
					if layer >= 0 {
						got.switches++
						if pkt.SequenceNumber == last+1 && pkt.Payload[1] != 0 {
							got.badSwitches++
						}
					}
					layer = l
				}
				last = pkt.SequenceNumber
				if time.Now().After(half) {
					got.packets[layer]++
				}
			}
		}
		for _, r := range rec.Poll(time.Now()) {
			raw, err := r.Marshal()
			if err != nil {
				t.Error(err)
				continue
			}
			_, _ = conn.WriteTo(raw, server)
		}
	}
}

// runSim publishes simulcast video to one subscriber per capacity and returns what each received.
func runSim(t *testing.T, oneWayDelay, interval, duration time.Duration, capacities ...float64) []simReceived {
	t.Helper()
	// Transports are created in the order publisher, subscriber for each client.
	var (
		transports []*simTransport
		conns      []*netsim.PacketConn
		servers    []net.Addr
		nets       []*netsim.Net
	)
	add := func(capacity float64) {
		tr, conn, server, n := simLink(t, capacity, oneWayDelay)
		transports, conns, servers, nets = append(transports, tr), append(conns, conn), append(servers, server), append(nets, n)
	}
	add(10_000_000)
	add(10_000_000)
	for _, c := range capacities {
		add(10_000_000)
		add(c)
	}
	next := 0
	s := newSFU(slog.New(slog.DiscardHandler), func(*slog.Logger) (transportConn, error) {
		next++
		return transports[next-1], nil
	}, newGCC)

	publisherPeer := newFakePeer("pub")
	if err := s.Handle(publisherPeer, Message{Type: TypePublishOffer, SDP: ridOffer()}); err != nil {
		t.Fatal(err)
	}
	// Subscribers publish audio only, and send none.
	audioOnly := strings.Replace(ridOffer()[:strings.Index(ridOffer(), "m=video")], "BUNDLE 0 1", "BUNDLE 0", 1)

	done := make(chan struct{})
	var wg sync.WaitGroup
	half := time.Now().Add(duration / 2)
	got := make([]simReceived, len(capacities))
	peers := []*fakePeer{publisherPeer}
	for i := range capacities {
		p := newFakePeer(fmt.Sprintf("sub%d", i))
		peers = append(peers, p)
		if err := s.Handle(p, Message{Type: TypePublishOffer, SDP: audioOnly}); err != nil {
			t.Fatal(err)
		}
		receiveMessage(t, p, TypePublishAnswer)
		offer := receiveMessage(t, p, TypeSubscribeOffer).SDP
		if _, err := jsep.Parse(offer); err != nil {
			t.Fatal(err)
		}
		c := 3 + 2*i
		wg.Go(func() { simSubscribe(t, conns[c], servers[c], interval, half, &got[i]) })
		if err := s.Handle(p, Message{Type: TypeSubscribeAnswer, SDP: browserAnswer(t, offer, "ufrag", "passwordpasswordpassword", "sha-256 AB:CD", true)}); err != nil {
			t.Fatal(err)
		}
	}
	simPublish(conns[0], servers[0], done, &wg)

	time.Sleep(duration)
	close(done)
	for _, p := range peers {
		s.Disconnect(p)
	}
	for _, n := range nets {
		_ = n.Close()
	}
	wg.Wait()
	return got
}

func TestLayerSelection(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		oneWayDelay, interval time.Duration
	}{
		{"wan", 20 * time.Millisecond, feedback.DefaultInterval},
		{"near-zero RTT", 100 * time.Microsecond, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				got := runSim(t, tc.oneWayDelay, tc.interval, time.Minute, 5_000_000, 900_000, 350_000)
				for i, want := range []int{2, 1, 0} {
					r := got[i]
					total := r.packets[0] + r.packets[1] + r.packets[2]
					t.Logf("subscriber %d: packets per layer %v, %d switches", i, r.packets, r.switches)
					if total == 0 || r.packets[want] < total*8/10 {
						t.Errorf("subscriber %d: packets per layer %v, want mostly layer %s", i, r.packets, simLayers[want].rid)
					}
					if r.badSwitches > 0 {
						t.Errorf("subscriber %d: %d switches without a keyframe", i, r.badSwitches)
					}
				}
			})
		})
	}
}
