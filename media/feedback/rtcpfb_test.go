package feedback

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/pion/rtcpfb"
	"github.com/mengelbart/cca/rtpcc"
	"github.com/pion/rtcp"
)

// TestReportsParseInRTCPFB checks that cca/pion/rtcpfb reads loss and arrival times from the marshaled reports.
func TestReportsParseInRTCPFB(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	r := newRecorder(t, func(c *Config) { c.MaxSize = 200 })
	var conv rtcpfb.Converter
	want := map[uint16]time.Time{}
	got := map[uint16]cca.Time{}
	lost := map[uint16]bool{}
	parse := func(pkts []rtcp.Packet) {
		for _, p := range pkts {
			raw, err := p.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := rtcp.Unmarshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			fb, ok, err := conv.Packet(decoded[0])
			if err != nil || !ok {
				t.Fatalf("convert: ok=%v err=%v", ok, err)
			}
			if fb.Key != rtpcc.KeyTransportSeq {
				t.Fatalf("key %v", fb.Key)
			}
			for _, res := range fb.Packets {
				if res.Received {
					got[res.Seq] = res.Arrival
				} else {
					lost[res.Seq] = true
				}
			}
		}
	}
	// The sequence numbers wrap and the gaps in time need large deltas.
	seq, at := uint16(65000), t0
	for i := range 2000 {
		seq++
		if rng.IntN(10) == 0 {
			continue
		}
		at = at.Add(time.Duration(rng.IntN(5000)) * time.Microsecond)
		if i%300 == 299 {
			at = at.Add(200 * time.Millisecond)
		}
		want[seq] = at
		rec(t, r, seq, at)
		parse(r.Poll(at))
	}
	parse(r.Flush())

	if len(got) != len(want) {
		t.Fatalf("%d packets received, %d recorded", len(got), len(want))
	}
	for s := range lost {
		if _, ok := want[s]; ok {
			t.Fatalf("seq %d reported lost", s)
		}
	}
	// Arrival times have their own epoch, so compare them relative to one packet.
	ref := uint16(65001)
	for want[ref].IsZero() {
		ref++
	}
	for s, a := range want {
		diff := got[s].Sub(got[ref]) - a.Sub(want[ref])
		if diff.Abs() >= deltaUnit*time.Microsecond {
			t.Fatalf("seq %d: arrival off by %v", s, diff)
		}
	}
}
