package pacer

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/pion/rtcpfb"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const extID = 5

// fakeController allows window bytes in flight, one packet per interval.
type fakeController struct {
	cca.Controller
	window   int
	interval time.Duration
	nextSend cca.Time

	acked, lost []uint64
}

func (c *fakeController) OnPacketSent(now cca.Time, _ uint64, _ int, _ bool) {
	c.nextSend = now.Add(c.interval)
}
func (c *fakeController) CanSend(inFlight int) bool                     { return inFlight < c.window }
func (c *fakeController) HasPacingBudget(n cca.Time) bool               { return !n.Before(c.nextSend) }
func (c *fakeController) TimeUntilSend() (cca.Time, bool)               { return c.nextSend, true }
func (c *fakeController) PacingRate() uint64                            { return 1234 }
func (c *fakeController) OnRTTSample(cca.Time, cca.Time, time.Duration) {}
func (c *fakeController) OnPacketLost(seq uint64, _ int)                { c.lost = append(c.lost, seq) }
func (c *fakeController) OnSpuriousLoss(uint64)                         {}
func (c *fakeController) OnPacketAcked(p cca.AckedPacket, _ int) {
	c.acked = append(c.acked, p.Seq)
}

type written struct {
	seq uint16
	at  time.Duration
}

// sink records the packets a Pacer writes.
type sink struct {
	t     *testing.T
	start time.Time
	sent  []written
	fail  bool
}

func (s *sink) write(b []byte, _ transport.ECN) (time.Time, error) {
	if s.fail {
		return time.Time{}, errors.New("write failed")
	}
	var h rtp.Header
	if _, err := h.Unmarshal(b); err != nil {
		s.t.Error(err)
	}
	seq, ok := rtcpfb.TransportSeq(&h, extID)
	if !ok {
		s.t.Error("packet without transport-wide sequence number")
	}
	s.sent = append(s.sent, written{seq, time.Since(s.start)})
	return time.Now(), nil
}

// start runs a Pacer until the test ends. It must be called in a synctest bubble.
func start(t *testing.T, c *fakeController, opts Options) (*Pacer, *sink) {
	t.Helper()
	s := &sink{t: t, start: time.Now()}
	opts.TransportCCExtensionID = extID
	var p *Pacer
	if c == nil {
		p = New(nil, s.write, opts)
	} else {
		p = New(func(cca.Config) cca.Controller { return c }, s.write, opts)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- p.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run: %v", err)
		}
	})
	return p, s
}

func enqueue(t *testing.T, p *Pacer, n int) {
	t.Helper()
	for i := range n {
		pkt := &rtp.Packet{Header: rtp.Header{Version: 2, SSRC: 1, SequenceNumber: uint16(i)}, Payload: make([]byte, 1000)}
		if err := p.Enqueue(pkt); err != nil {
			t.Fatal(err)
		}
	}
}

// ack returns a transport-cc report for the received sequence numbers from 0 to n-1.
func ack(n int) []rtcp.Packet {
	deltas := make([]*rtcp.RecvDelta, n)
	for i := range deltas {
		deltas[i] = &rtcp.RecvDelta{Type: rtcp.TypeTCCPacketReceivedSmallDelta}
	}
	return []rtcp.Packet{&rtcp.TransportLayerCC{
		PacketStatusCount: uint16(n),
		PacketChunks: []rtcp.PacketStatusChunk{&rtcp.RunLengthChunk{
			PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta, RunLength: uint16(n),
		}},
		RecvDeltas: deltas,
	}}
}

func checkSent(t *testing.T, s *sink, want ...time.Duration) {
	t.Helper()
	synctest.Wait()
	if len(s.sent) != len(want) {
		t.Fatalf("sent %d packets, want %d: %v", len(s.sent), len(want), s.sent)
	}
	for i, w := range s.sent {
		if w.seq != uint16(i) || w.at != want[i] {
			t.Fatalf("packet %d: seq %d at %v, want seq %d at %v", i, w.seq, w.at, i, want[i])
		}
	}
}

func TestUnpaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, s := start(t, nil, Options{})
		enqueue(t, p, 3)
		checkSent(t, s, 0, 0, 0)
		if err := p.HandleRTCP(ack(3), time.Now()); err != nil || p.Rate() != 0 {
			t.Fatalf("err %v, rate %d", err, p.Rate())
		}
	})
}

func TestPacingInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &fakeController{window: 1 << 20, interval: 10 * time.Millisecond}
		p, s := start(t, c, Options{})
		enqueue(t, p, 3)
		time.Sleep(time.Second)
		checkSent(t, s, 0, 10*time.Millisecond, 20*time.Millisecond)
		if p.Rate() != 1234 {
			t.Fatalf("rate %d", p.Rate())
		}
	})
}

func TestFeedbackOpensWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &fakeController{window: 2000}
		p, s := start(t, c, Options{})
		enqueue(t, p, 4)
		checkSent(t, s, 0, 0)
		time.Sleep(100 * time.Millisecond)
		if err := p.HandleRTCP(ack(2), time.Now()); err != nil {
			t.Fatal(err)
		}
		checkSent(t, s, 0, 0, 100*time.Millisecond, 100*time.Millisecond)
		if len(c.acked) != 2 {
			t.Fatalf("acked %v", c.acked)
		}
	})
}

func TestFeedbackTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &fakeController{window: 1}
		p, s := start(t, c, Options{FeedbackTimeout: time.Second})
		enqueue(t, p, 3)
		time.Sleep(time.Hour)
		checkSent(t, s, 0, time.Second, 3*time.Second)
	})
}

func TestLossTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &fakeController{window: 1 << 20}
		p, s := start(t, c, Options{})
		enqueue(t, p, 2)
		synctest.Wait()
		time.Sleep(80 * time.Millisecond)
		// Only the second packet is acknowledged.
		fb := ack(1)
		fb[0].(*rtcp.TransportLayerCC).BaseSequenceNumber = 1
		if err := p.HandleRTCP(fb, time.Now()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		lost := func() []uint64 {
			p.mu.Lock()
			defer p.mu.Unlock()
			return slices.Clone(c.lost)
		}
		if l := lost(); len(l) != 0 {
			t.Fatalf("lost early: %v", l)
		}
		// The time threshold is 9/8 of the RTT.
		time.Sleep(10 * time.Millisecond)
		checkSent(t, s, 0, 0)
		if l := lost(); !slices.Equal(l, []uint64{0}) {
			t.Fatalf("lost %v", l)
		}
	})
}

func TestFailedWriteLeavesNothingInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &fakeController{window: 1}
		p, s := start(t, c, Options{})
		s.fail = true
		enqueue(t, p, 3)
		synctest.Wait()
		s.fail = false
		enqueue(t, p, 1)
		synctest.Wait()
		if len(s.sent) != 1 || s.sent[0].at != 0 {
			t.Fatalf("sent %v", s.sent)
		}
	})
}

func TestQueuedBytes(t *testing.T) {
	p := New(nil, func([]byte, transport.ECN) (time.Time, error) { return time.Now(), nil }, Options{})
	want := 0
	for range 3 {
		pkt := &rtp.Packet{Header: rtp.Header{Version: 2}, Payload: make([]byte, 100)}
		want += pkt.MarshalSize()
		if err := p.Enqueue(pkt); err != nil {
			t.Fatal(err)
		}
	}
	if got := p.QueuedBytes(); got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
	for range 3 {
		p.next(time.Now())
	}
	if got := p.QueuedBytes(); got != 0 {
		t.Fatalf("got %d after sending, want 0", got)
	}
}

func TestQueueFull(t *testing.T) {
	p := New(nil, nil, Options{MaxQueue: 1})
	enqueue(t, p, 1)
	if err := p.Enqueue(&rtp.Packet{}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("got %v", err)
	}
}
