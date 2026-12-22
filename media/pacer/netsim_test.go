package pacer_test

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/registry"
	"github.com/mengelbart/netsim"
	"github.com/mengelbart/netsim/delay"
	"github.com/mengelbart/netsim/ratelimit"
	"github.com/mengelbart/rtc/media/feedback"
	"github.com/mengelbart/rtc/media/pacer"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// scenario is one sender on a link towards the receiver.
type scenario struct {
	capacity float64
	duration time.Duration
	format   feedback.Format
	ecn      transport.ECN
	// marker marks packets towards the receiver.
	marker marker
}

func link(rate float64) []netsim.Node {
	return []netsim.Node{
		netsim.NewQueueNode(ratelimit.NewQueue(rate, 1500, int(rate/8/10), false)), // 100 ms queue
		netsim.NewQueueNode(delay.NewQueue(20 * time.Millisecond)),
	}
}

// marker sets CE on every nth ECN capable packet, zero marks none.
type marker struct{ every int }

func (m marker) Link(pw netsim.PacketWriter) netsim.PacketWriter {
	count := 0
	return netsim.PacketWriterFunc(func(b []byte, pi netsim.PacketInfo) (int, error) {
		if m.every > 0 && pi.ECN != netsim.ECNNonECT {
			if count++; count%m.every == 0 {
				pi.ECN = netsim.ECNCE
			}
		}
		return pw.WritePacket(b, pi)
	})
}

func (marker) Close() error { return nil }

// ceCounter counts the CE events a controller gets.
type ceCounter struct {
	cca.Controller
	events *int
}

func (c ceCounter) OnECNCE(largestAcked uint64) {
	*c.events++
	c.Controller.OnECNCE(largestAcked)
}

// run sends media at the pacer's rate and returns the rate received after the
// first half of the duration and the number of CE events of the controller.
func run(t *testing.T, sc scenario) (rate float64, ceEvents int) {
	t.Helper()
	const extID = 1
	n := netsim.NewNet(append([]netsim.Node{sc.marker}, link(sc.capacity)...), link(10_000_000))
	listen := func(loc bool, addr string) *netsim.PacketConn {
		ap := netip.MustParseAddrPort(addr)
		nic := n.NIC(netsim.LeftLocation, ap.Addr())
		if loc {
			nic = n.NIC(netsim.RightLocation, ap.Addr())
		}
		c, err := nic.ListenPacket("udp", addr)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	snd, rcv := listen(false, "10.0.0.1:6000"), listen(true, "10.0.0.2:5000")

	opts := pacer.Options{ECN: sc.ecn}
	if sc.format == feedback.TransportCC {
		opts.TransportCCExtensionID = extID
	}
	p := pacer.New(
		func(cfg cca.Config) cca.Controller {
			c, _ := registry.New("gcc", cfg)
			return ceCounter{c, &ceEvents}
		},
		func(b []byte, ecn transport.ECN) (time.Time, error) {
			_, err := snd.WriteToECN(b, rcv.LocalAddr(), netsim.ECN(ecn))
			return time.Now(), err
		},
		opts,
	)
	ctx, cancel := context.WithTimeout(context.Background(), sc.duration)
	var wg sync.WaitGroup

	wg.Go(func() { _ = p.Run(ctx) })

	// Source: media produced at the target rate, as an adapting encoder would.
	wg.Go(func() {
		const tick = 10 * time.Millisecond
		var seq uint16
		var budget float64
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			budget += float64(p.Rate()) / 8 * tick.Seconds()
			for ; budget >= 1000; budget -= 1000 {
				seq++
				_ = p.Enqueue(&rtp.Packet{Header: rtp.Header{Version: 2, SSRC: 1, SequenceNumber: seq}, Payload: make([]byte, 988)})
			}
		}
	})

	// Receiver: records arrivals and returns reports.
	var received int
	half := time.Now().Add(sc.duration / 2)
	wg.Go(func() {
		rec, err := feedback.New(feedback.Config{Format: sc.format, ExtensionID: extID})
		if err != nil {
			t.Error(err)
			return
		}
		buf := make([]byte, 1500)
		for ctx.Err() == nil {
			deadline := rec.Next()
			_ = rcv.SetReadDeadline(deadline)
			if n, _, ecn, err := rcv.ReadFromECN(buf); err == nil {
				if err := rec.Record(buf[:n], time.Now(), uint8(ecn)); err != nil {
					t.Error(err)
				}
				if time.Now().After(half) && ctx.Err() == nil {
					received += n
				}
			}
			for _, r := range rec.Poll(time.Now()) {
				raw, err := r.Marshal()
				if err != nil {
					t.Error(err)
					continue
				}
				_, _ = rcv.WriteTo(raw, snd.LocalAddr())
			}
		}
	})

	wg.Go(func() {
		buf := make([]byte, 1500)
		for {
			n, _, err := snd.ReadFrom(buf)
			if err != nil {
				return
			}
			pkts, err := rtcp.Unmarshal(buf[:n])
			if err != nil {
				t.Error(err)
				continue
			}
			if err := p.HandleRTCP(pkts, time.Now()); err != nil {
				t.Error(err)
			}
		}
	})

	<-ctx.Done()
	cancel()
	_ = n.Close()
	wg.Wait()
	return float64(received*8) / (sc.duration / 2).Seconds(), ceEvents
}

var formats = []struct {
	name   string
	format feedback.Format
}{{"transport-cc", feedback.TransportCC}, {"ccfb", feedback.CCFB}}

func TestRateFollowsLink(t *testing.T) {
	for _, f := range formats {
		for _, capacity := range []float64{600_000, 3_000_000} {
			t.Run(fmt.Sprintf("%s/%.0f", f.name, capacity), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					got, _ := run(t, scenario{capacity: capacity, duration: time.Minute, format: f.format})
					t.Logf("received %.0f bit/s of %.0f", got, capacity)
					if got < 0.85*capacity || got > 1.01*capacity {
						t.Errorf("received %.0f bit/s on a %.0f bit/s link", got, capacity)
					}
				})
			})
		}
	}
}

// TestCEReachesController checks that CE marks reach the controller with CCFB
// if the packets are sent ECN capable.
func TestCEReachesController(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format feedback.Format
		ecn    transport.ECN
		want   bool
	}{
		{"ccfb", feedback.CCFB, transport.ECNECT0, true},
		{"ccfb not ECN capable", feedback.CCFB, transport.ECNNotECT, false},
		{"transport-cc", feedback.TransportCC, transport.ECNECT0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, events := run(t, scenario{capacity: 1_000_000, duration: 10 * time.Second, format: tc.format, ecn: tc.ecn, marker: marker{every: 50}})
				if (events > 0) != tc.want {
					t.Errorf("controller got %d CE events, want some: %v", events, tc.want)
				}
			})
		})
	}
}
