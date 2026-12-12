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
	"github.com/mengelbart/webrtc-go/media/feedback"
	"github.com/mengelbart/webrtc-go/media/pacer"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

func link(rate float64) []netsim.Node {
	return []netsim.Node{
		netsim.NewQueueNode(ratelimit.NewQueue(rate, 1500, int(rate/8/10), false)), // 100 ms queue
		netsim.NewQueueNode(delay.NewQueue(20 * time.Millisecond)),
	}
}

// run sends media at the pacer's rate over a link with the given capacity and
// returns the rate received after the first half of duration.
func run(t *testing.T, controller string, capacity float64, duration time.Duration) float64 {
	t.Helper()
	const extID = 1
	n := netsim.NewNet(link(capacity), link(10_000_000))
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
	sc, rc := listen(false, "10.0.0.1:6000"), listen(true, "10.0.0.2:5000")

	p := pacer.New(
		func(cfg cca.Config) cca.Controller {
			c, ok := registry.New(controller, cfg)
			if !ok {
				t.Fatalf("unknown controller %q", controller)
			}
			return c
		},
		func(b []byte, _ transport.ECN) (time.Time, error) {
			_, err := sc.WriteTo(b, rc.LocalAddr())
			return time.Now(), err
		},
		pacer.Options{TransportCCExtensionID: extID},
	)
	ctx, cancel := context.WithTimeout(context.Background(), duration)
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

	// Receiver: records arrivals and returns transport-cc reports.
	var received int
	half := time.Now().Add(duration / 2)
	wg.Go(func() {
		rec, err := feedback.New(feedback.Config{ExtensionID: extID})
		if err != nil {
			t.Error(err)
			return
		}
		buf := make([]byte, 1500)
		for ctx.Err() == nil {
			deadline := rec.Next()
			_ = rc.SetReadDeadline(deadline)
			if n, _, err := rc.ReadFrom(buf); err == nil {
				if err := rec.Record(buf[:n], time.Now(), 0); err != nil {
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
				_, _ = rc.WriteTo(raw, sc.LocalAddr())
			}
		}
	})

	wg.Go(func() {
		buf := make([]byte, 1500)
		for {
			n, _, err := sc.ReadFrom(buf)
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
	return float64(received*8) / (duration / 2).Seconds()
}

func TestRateFollowsLink(t *testing.T) {
	for _, controller := range registry.Names() {
		for _, capacity := range []float64{600_000, 3_000_000} {
			t.Run(fmt.Sprintf("%s/%.0f", controller, capacity), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					got := run(t, controller, capacity, time.Minute)
					t.Logf("received %.0f bit/s of %.0f", got, capacity)
					if got < 0.85*capacity || got > 1.01*capacity {
						t.Errorf("received %.0f bit/s on a %.0f bit/s link", got, capacity)
					}
				})
			})
		}
	}
}
