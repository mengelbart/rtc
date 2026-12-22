package feedback

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/pion/rtcpfb"
	"github.com/mengelbart/cca/rtpcc"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

func newCCFB(t *testing.T, mod func(*Config)) *Recorder {
	t.Helper()
	cfg := Config{Format: CCFB, SenderSSRC: 7}
	if mod != nil {
		mod(&cfg)
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// recRTP records a packet without header extensions.
func recRTP(t *testing.T, r *Recorder, ssrc uint32, seq uint16, at time.Time, ecn uint8) {
	t.Helper()
	b, err := (&rtp.Packet{Header: rtp.Header{Version: 2, SSRC: ssrc, SequenceNumber: seq}, Payload: []byte{1}}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Record(b, at, ecn); err != nil {
		t.Fatal(err)
	}
}

// remarshal returns the reports as decoded from the wire and checks their size and SSRCs.
func remarshal(t *testing.T, pkts []rtcp.Packet, maxSize int) []*rtcp.CCFeedbackReport {
	t.Helper()
	var out []*rtcp.CCFeedbackReport
	for _, p := range pkts {
		raw, err := p.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > maxSize {
			t.Fatalf("report of %d bytes, limit %d", len(raw), maxSize)
		}
		decoded, err := rtcp.Unmarshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		fb, ok := decoded[0].(*rtcp.CCFeedbackReport)
		if !ok || fb.SenderSSRC != 7 {
			t.Fatalf("decoded %T %+v", decoded[0], decoded[0])
		}
		seen := map[uint32]bool{}
		for _, b := range fb.ReportBlocks {
			if seen[b.MediaSSRC] {
				t.Fatalf("two blocks for SSRC %d in one report", b.MediaSSRC)
			}
			seen[b.MediaSSRC] = true
		}
		out = append(out, fb)
	}
	return out
}

func checkBlock(t *testing.T, b rtcp.CCFeedbackReportBlock, ssrc uint32, begin uint16, received ...bool) {
	t.Helper()
	ok := b.MediaSSRC == ssrc && b.BeginSequence == begin && len(b.MetricBlocks) == len(received)
	for i := 0; ok && i < len(received); i++ {
		ok = b.MetricBlocks[i].Received == received[i]
	}
	if !ok {
		t.Fatalf("block %+v, want SSRC %d from %d received %v", b, ssrc, begin, received)
	}
}

func TestCCFBReport(t *testing.T) {
	r := newCCFB(t, nil)
	recRTP(t, r, 20, 65535, t0, 1)
	recRTP(t, r, 10, 5, t0.Add(10*time.Millisecond), 2)
	recRTP(t, r, 20, 1, t0.Add(20*time.Millisecond), 3)
	if got := r.Pending(); got != 3 {
		t.Fatalf("%d packets pending", got)
	}
	if got, want := r.Next(), t0.Add(DefaultInterval); !got.Equal(want) {
		t.Fatalf("next %v, want %v", got, want)
	}
	now := t0.Add(DefaultInterval)
	fbs := remarshal(t, r.Poll(now), DefaultMaxSize)
	if len(fbs) != 1 || len(fbs[0].ReportBlocks) != 2 || r.Pending() != 0 || !r.Next().IsZero() {
		t.Fatalf("reports %+v, %d pending", fbs, r.Pending())
	}
	blocks := fbs[0].ReportBlocks
	checkBlock(t, blocks[0], 10, 5, true)
	checkBlock(t, blocks[1], 20, 65535, true, false, true)
	if m := blocks[1].MetricBlocks; m[0].ECN != rtcp.ECNECT1 || m[2].ECN != rtcp.ECNCE || blocks[0].MetricBlocks[0].ECN != rtcp.ECNECT0 {
		t.Errorf("ECN of %+v", blocks)
	}
	// 50 ms are 51.2 units of 1/1024 s.
	if got := blocks[1].MetricBlocks[0].ArrivalTimeOffset; got != 51 {
		t.Errorf("arrival time offset %d, want 51", got)
	}
	// The RTCP sender report timestamp of the same instant.
	sec, frac := uint32(now.Unix()+2208988800), uint32(uint64(now.Nanosecond())<<32/1e9)
	if want := sec<<16 | frac>>16; fbs[0].ReportTimestamp != want {
		t.Errorf("report timestamp %#x, want %#x", fbs[0].ReportTimestamp, want)
	}
}

func TestCCFBLossAndLatePackets(t *testing.T) {
	r := newCCFB(t, nil)
	recRTP(t, r, 1, 10, t0, 0)
	recRTP(t, r, 1, 13, t0, 0)
	r.Flush()
	recRTP(t, r, 1, 11, t0, 0)
	recRTP(t, r, 1, 16, t0, 0)
	recRTP(t, r, 2, 100, t0, 0)
	fbs := remarshal(t, r.Flush(), DefaultMaxSize)
	if len(fbs) != 2 || len(fbs[0].ReportBlocks) != 1 || len(fbs[1].ReportBlocks) != 2 {
		t.Fatalf("reports %+v", fbs)
	}
	checkBlock(t, fbs[0].ReportBlocks[0], 1, 11, true)
	checkBlock(t, fbs[1].ReportBlocks[0], 1, 14, false, false, true)
	checkBlock(t, fbs[1].ReportBlocks[1], 2, 100, true)
}

func TestCCFBDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second uint8
		want          rtcp.ECN
	}{
		{"first copy", 2, 1, rtcp.ECNECT0},
		{"CE on the second copy", 2, 3, rtcp.ECNCE},
		{"CE on the first copy", 3, 2, rtcp.ECNCE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCCFB(t, nil)
			recRTP(t, r, 1, 1, t0, tc.first)
			recRTP(t, r, 1, 1, t0.Add(time.Second), tc.second)
			fbs := remarshal(t, r.Flush(), DefaultMaxSize)
			m := fbs[0].ReportBlocks[0].MetricBlocks
			if len(m) != 1 || m[0].ECN != tc.want || m[0].ArrivalTimeOffset != 1024 {
				t.Errorf("metrics %+v, want %v one second before the report", m, tc.want)
			}
		})
	}
}

func TestCCFBArrivalOffsetLimit(t *testing.T) {
	r := newCCFB(t, nil)
	recRTP(t, r, 1, 1, t0, 0)
	recRTP(t, r, 1, 2, t0.Add(20*time.Second), 0)
	m := remarshal(t, r.Flush(), DefaultMaxSize)[0].ReportBlocks[0].MetricBlocks
	if m[0].ArrivalTimeOffset != 0x1FFE || m[1].ArrivalTimeOffset != 0 {
		t.Errorf("metrics %+v", m)
	}
}

func TestCCFBSkipsLongLoss(t *testing.T) {
	r := newCCFB(t, nil)
	recRTP(t, r, 1, 1, t0, 0)
	recRTP(t, r, 1, 2+maxCCFBLoss, t0, 0)
	count := 0
	for _, fb := range remarshal(t, r.Flush(), DefaultMaxSize) {
		for _, b := range fb.ReportBlocks {
			count += len(b.MetricBlocks)
		}
	}
	if count != maxCCFBLoss+2 {
		t.Errorf("%d sequence numbers reported, want %d", count, maxCCFBLoss+2)
	}

	recRTP(t, r, 1, 2+maxCCFBLoss+20000, t0, 0)
	fbs := remarshal(t, r.Flush(), DefaultMaxSize)
	if len(fbs) != 1 || len(fbs[0].ReportBlocks) != 1 {
		t.Fatalf("reports %+v", fbs)
	}
	checkBlock(t, fbs[0].ReportBlocks[0], 1, 2+maxCCFBLoss+20000, true)
}

func TestCCFBDueEarlyAcrossSSRCs(t *testing.T) {
	r := newCCFB(t, func(c *Config) { c.MaxPackets = 4 })
	recRTP(t, r, 1, 1, t0, 0)
	recRTP(t, r, 2, 1, t0, 0)
	recRTP(t, r, 2, 2, t0, 0)
	if r.Poll(t0) != nil {
		t.Fatal("report before MaxPackets")
	}
	recRTP(t, r, 1, 2, t0, 0)
	if len(r.Poll(t0)) != 1 {
		t.Fatal("no report at MaxPackets")
	}
}

func TestCCFBLimitsSSRCs(t *testing.T) {
	r := newCCFB(t, nil)
	const active = 1 << 20
	for i := range 4 * maxSSRCs {
		at := t0.Add(time.Duration(i) * time.Millisecond)
		recRTP(t, r, active, uint16(i), at, 0)
		recRTP(t, r, uint32(i), 1, at, 0)
		r.Poll(at)
	}
	if len(r.seqs) != maxSSRCs {
		t.Errorf("state for %d SSRCs, want %d", len(r.seqs), maxSSRCs)
	}
	if s := r.seqs[active]; s == nil || s.highest != 4*maxSSRCs-1 {
		t.Errorf("active SSRC was dropped: %+v", s)
	}
}

type packetID struct {
	ssrc uint32
	seq  uint16
}

// TestCCFBParsesInRTCPFB checks that cca/pion/rtcpfb reads loss, ECN and arrival times of several
// reordered and wrapping streams from the marshaled reports.
func TestCCFBParsesInRTCPFB(t *testing.T) {
	for _, maxSize := range []int{24, 61, 200, DefaultMaxSize} {
		rng := rand.New(rand.NewPCG(5, 6))
		r := newCCFB(t, func(c *Config) { c.MaxSize = maxSize })
		type arrived struct {
			at  time.Time
			ecn uint8
		}
		want := map[packetID]arrived{}
		got := map[packetID]rtpcc.PacketResult{}
		var conv rtcpfb.Converter
		parse := func(pkts []rtcp.Packet) {
			for _, p := range remarshal(t, pkts, maxSize) {
				fb, ok, err := conv.Packet(p)
				if err != nil || !ok || fb.Key != rtpcc.KeyRTPSeq {
					t.Fatalf("convert: key=%v ok=%v err=%v", fb.Key, ok, err)
				}
				for _, res := range fb.Packets {
					id := packetID{res.SSRC, res.Seq}
					if _, recorded := want[id]; res.Received != recorded {
						t.Fatalf("%+v reported received=%v", id, res.Received)
					}
					if !res.Received {
						continue
					}
					if _, dup := got[id]; dup {
						t.Fatalf("%+v reported twice", id)
					}
					got[id] = res
				}
			}
		}
		at := t0
		for i := range 3000 {
			at = at.Add(time.Duration(rng.IntN(2000)) * time.Microsecond)
			// Swap neighbors to reorder within and across reports.
			id := packetID{uint32(1 + i%3), uint16(65000 + (i/3 ^ 1))}
			if rng.IntN(10) == 0 {
				continue
			}
			ecn := uint8(rng.IntN(4))
			want[id] = arrived{at, ecn}
			recRTP(t, r, id.ssrc, id.seq, at, ecn)
			parse(r.Poll(at))
		}
		parse(r.Flush())

		if len(got) != len(want) {
			t.Fatalf("max size %d: %d packets reported, %d recorded", maxSize, len(got), len(want))
		}
		// The report timestamp counts seconds modulo 2^16.
		epoch := time.Unix((t0.Unix()+ntpEpochOffset)>>16<<16-ntpEpochOffset, 0)
		for id, w := range want {
			g := got[id]
			if uint8(g.ECN) != w.ecn {
				t.Fatalf("%+v: ECN %d, want %d", id, g.ECN, w.ecn)
			}
			if diff := g.Arrival.Sub(cca.Time(0)) - w.at.Sub(epoch); diff.Abs() > time.Millisecond {
				t.Fatalf("%+v: arrival off by %v", id, diff)
			}
		}
	}
}
