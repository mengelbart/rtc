package rewrite

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/pion/rtp"
)

const (
	outSSRC = 0xAAAA
	layerA  = 1
	layerB  = 2
	rate    = 90000
)

var t0 = time.Unix(1000, 0)

type in struct {
	ssrc uint32
	seq  uint16
	ts   uint32
	at   time.Duration
}

type out struct {
	drop bool
	seq  uint16
	ts   uint32
}

type step struct {
	switchTo uint32 // applied instead of a packet when nonzero
	pkt      in
	want     out
}

func TestRewrite(t *testing.T) {
	drop := out{drop: true}
	ms := time.Millisecond
	tests := []struct {
		name  string
		first uint32
		steps []step
	}{
		{
			name:  "identity on first source",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 10, 1000, 0}, want: out{seq: 10, ts: 1000}},
				{pkt: in{layerA, 11, 1000, ms}, want: out{seq: 11, ts: 1000}},
				{pkt: in{layerA, 12, 4000, 33 * ms}, want: out{seq: 12, ts: 4000}},
			},
		},
		{
			name:  "drops packets of other sources",
			first: layerA,
			steps: []step{
				{pkt: in{layerB, 500, 5, 0}, want: drop},
				{pkt: in{layerA, 10, 1000, 0}, want: out{seq: 10, ts: 1000}},
				{pkt: in{layerB, 501, 6, ms}, want: drop},
				{pkt: in{layerA, 11, 1000, ms}, want: out{seq: 11, ts: 1000}},
			},
		},
		{
			name:  "sequence wraparound",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 65534, 100, 0}, want: out{seq: 65534, ts: 100}},
				{pkt: in{layerA, 65535, 100, ms}, want: out{seq: 65535, ts: 100}},
				{pkt: in{layerA, 0, 100, 2 * ms}, want: out{seq: 0, ts: 100}},
				{pkt: in{layerA, 1, 100, 3 * ms}, want: out{seq: 1, ts: 100}},
			},
		},
		{
			name:  "timestamp wraparound",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 1, 0xFFFFFF00, 0}, want: out{seq: 1, ts: 0xFFFFFF00}},
				{pkt: in{layerA, 2, 0x100, 10 * ms}, want: out{seq: 2, ts: 0x100}},
			},
		},
		{
			name:  "loss keeps the gap",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 10, 1000, 0}, want: out{seq: 10, ts: 1000}},
				{pkt: in{layerA, 14, 1000, ms}, want: out{seq: 14, ts: 1000}},
			},
		},
		{
			name:  "reordering within a source",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 10, 1000, 0}, want: out{seq: 10, ts: 1000}},
				{pkt: in{layerA, 12, 1000, ms}, want: out{seq: 12, ts: 1000}},
				{pkt: in{layerA, 11, 1000, 2 * ms}, want: out{seq: 11, ts: 1000}},
			},
		},
		{
			name:  "switch is contiguous and advances timestamp by elapsed time",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 100, 1000, 0}, want: out{seq: 100, ts: 1000}},
				{pkt: in{layerA, 101, 1000, ms}, want: out{seq: 101, ts: 1000}},
				{switchTo: layerB},
				{pkt: in{layerA, 102, 1000, 2 * ms}, want: drop},
				// 100 ms after the last forwarded packet is 9000 ticks.
				{pkt: in{layerB, 60000, 777000, 101 * ms}, want: out{seq: 102, ts: 1000 + 9000}},
				{pkt: in{layerB, 60001, 780000, 134 * ms}, want: out{seq: 103, ts: 1000 + 9000 + 3000}},
			},
		},
		{
			name:  "switch with simultaneous arrival still advances the timestamp",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 1, 5000, 0}, want: out{seq: 1, ts: 5000}},
				{switchTo: layerB},
				{pkt: in{layerB, 9, 1, 0}, want: out{seq: 2, ts: 5001}},
			},
		},
		{
			name:  "switch across sequence wraparound",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 65535, 10, 0}, want: out{seq: 65535, ts: 10}},
				{switchTo: layerB},
				{pkt: in{layerB, 65535, 99, 10 * ms}, want: out{seq: 0, ts: 10 + 900}},
				{pkt: in{layerB, 0, 99, 11 * ms}, want: out{seq: 1, ts: 10 + 900}},
			},
		},
		{
			name:  "packets older than the switch are dropped",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 1, 0, 0}, want: out{seq: 1, ts: 0}},
				{switchTo: layerB},
				{pkt: in{layerB, 200, 0, 10 * ms}, want: out{seq: 2, ts: 900}},
				{pkt: in{layerB, 199, 0, 11 * ms}, want: drop},
				{pkt: in{layerB, 65000, 0, 12 * ms}, want: drop},
				{pkt: in{layerB, 202, 0, 13 * ms}, want: out{seq: 4, ts: 900}},
				{pkt: in{layerB, 201, 0, 14 * ms}, want: out{seq: 3, ts: 900}},
			},
		},
		{
			name:  "late packet of the old source after a switch is dropped",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 10, 0, 0}, want: out{seq: 10, ts: 0}},
				{pkt: in{layerA, 12, 0, ms}, want: out{seq: 12, ts: 0}},
				{switchTo: layerB},
				{pkt: in{layerA, 11, 0, 2 * ms}, want: drop},
				{pkt: in{layerB, 50, 0, 3 * ms}, want: out{seq: 13, ts: 180}},
			},
		},
		{
			name:  "switch back",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 100, 1000, 0}, want: out{seq: 100, ts: 1000}},
				{switchTo: layerB},
				{pkt: in{layerB, 5000, 0, 100 * ms}, want: out{seq: 101, ts: 10000}},
				{pkt: in{layerB, 5001, 3000, 133 * ms}, want: out{seq: 102, ts: 13000}},
				{switchTo: layerA},
				{pkt: in{layerB, 5002, 6000, 140 * ms}, want: drop},
				// Layer A continues far from where it stopped and stays contiguous.
				{pkt: in{layerA, 400, 900000, 233 * ms}, want: out{seq: 103, ts: 13000 + 9000}},
				{pkt: in{layerA, 401, 903000, 266 * ms}, want: out{seq: 104, ts: 13000 + 9000 + 3000}},
				{pkt: in{layerA, 399, 900000, 267 * ms}, want: drop},
			},
		},
		{
			name:  "reordering after a switch back",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 1, 0, 0}, want: out{seq: 1, ts: 0}},
				{switchTo: layerB},
				{pkt: in{layerB, 10, 0, ms}, want: out{seq: 2, ts: 90}},
				{switchTo: layerA},
				{pkt: in{layerA, 2, 0, 2 * ms}, want: out{seq: 3, ts: 180}},
				{pkt: in{layerA, 4, 0, 3 * ms}, want: out{seq: 5, ts: 180}},
				{pkt: in{layerA, 3, 0, 4 * ms}, want: out{seq: 4, ts: 180}},
			},
		},
		{
			name:  "switch before any packet",
			first: layerA,
			steps: []step{
				{switchTo: layerB},
				{pkt: in{layerA, 1, 0, 0}, want: drop},
				{pkt: in{layerB, 7, 123, ms}, want: out{seq: 7, ts: 123}},
			},
		},
		{
			name:  "switching to the current source is a no-op",
			first: layerA,
			steps: []step{
				{pkt: in{layerA, 1, 0, 0}, want: out{seq: 1, ts: 0}},
				{switchTo: layerA},
				{pkt: in{layerA, 2, 0, ms}, want: out{seq: 2, ts: 0}},
				{pkt: in{layerA, 3, 0, 2 * ms}, want: out{seq: 3, ts: 0}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hdr := New(outSSRC, rate)
			raw := New(outSSRC, rate)
			hdr.SwitchTo(tt.first)
			raw.SwitchTo(tt.first)
			for i, s := range tt.steps {
				if s.switchTo != 0 {
					hdr.SwitchTo(s.switchTo)
					raw.SwitchTo(s.switchTo)
					continue
				}
				now := t0.Add(s.pkt.at)

				h := rtp.Header{Version: 2, SSRC: s.pkt.ssrc, SequenceNumber: s.pkt.seq, Timestamp: s.pkt.ts}
				ok := hdr.Rewrite(&h, now)
				if ok == s.want.drop {
					t.Fatalf("step %d: forwarded = %v, want %v", i, ok, !s.want.drop)
				}
				if !ok {
					if h.SSRC != s.pkt.ssrc || h.SequenceNumber != s.pkt.seq || h.Timestamp != s.pkt.ts {
						t.Fatalf("step %d: dropped header was modified: %+v", i, h)
					}
				} else if h.SSRC != outSSRC || h.SequenceNumber != s.want.seq || h.Timestamp != s.want.ts {
					t.Fatalf("step %d: got ssrc=%x seq=%d ts=%d, want seq=%d ts=%d",
						i, h.SSRC, h.SequenceNumber, h.Timestamp, s.want.seq, s.want.ts)
				}

				b := make([]byte, 14)
				b[0] = 0x80
				binary.BigEndian.PutUint16(b[2:], s.pkt.seq)
				binary.BigEndian.PutUint32(b[4:], s.pkt.ts)
				binary.BigEndian.PutUint32(b[8:], s.pkt.ssrc)
				b[12], b[13] = 0xDE, 0xAD
				rok := raw.RewritePacket(b, now)
				if rok != ok {
					t.Fatalf("step %d: RewritePacket forwarded = %v, Rewrite %v", i, rok, ok)
				}
				if rok && (binary.BigEndian.Uint16(b[2:]) != h.SequenceNumber ||
					binary.BigEndian.Uint32(b[4:]) != h.Timestamp ||
					binary.BigEndian.Uint32(b[8:]) != h.SSRC ||
					b[12] != 0xDE || b[13] != 0xAD) {
					t.Fatalf("step %d: raw result differs: % x", i, b)
				}
			}
		})
	}
}

func TestRewritePacketShort(t *testing.T) {
	r := New(outSSRC, rate)
	r.SwitchTo(layerA)
	if r.RewritePacket(make([]byte, 11), t0) {
		t.Fatal("short packet forwarded")
	}
}

func TestNoSource(t *testing.T) {
	r := New(outSSRC, rate)
	h := rtp.Header{SSRC: layerA}
	if r.Rewrite(&h, t0) {
		t.Fatal("forwarded without a source")
	}
	if _, ok := r.Source(); ok {
		t.Fatal("source reported")
	}
}

func TestUnmap(t *testing.T) {
	r := New(outSSRC, rate)
	fwd := func(ssrc uint32, seq uint16, at time.Duration) {
		t.Helper()
		h := rtp.Header{SSRC: ssrc, SequenceNumber: seq}
		if !r.Rewrite(&h, t0.Add(at)) {
			t.Fatalf("packet %d dropped", seq)
		}
	}
	type want struct {
		out  uint16
		ssrc uint32
		seq  uint16
		ok   bool
	}

	if _, _, ok := r.Unmap(0); ok {
		t.Fatal("Unmap before any packet succeeded")
	}

	r.SwitchTo(layerA)
	fwd(layerA, 65534, 0)
	fwd(layerA, 65535, 0)
	r.SwitchTo(layerB)
	fwd(layerB, 300, time.Millisecond) // output 0
	fwd(layerB, 301, time.Millisecond) // output 1
	r.SwitchTo(layerA)
	fwd(layerA, 9000, 2*time.Millisecond) // output 2

	for _, w := range []want{
		{65533, 0, 0, false},
		{65534, layerA, 65534, true},
		{65535, layerA, 65535, true},
		{0, layerB, 300, true},
		{1, layerB, 301, true},
		{2, layerA, 9000, true},
		{3, 0, 0, false},
	} {
		ssrc, seq, ok := r.Unmap(w.out)
		if ok != w.ok || (ok && (ssrc != w.ssrc || seq != w.seq)) {
			t.Errorf("Unmap(%d) = %d, %d, %v; want %d, %d, %v", w.out, ssrc, seq, ok, w.ssrc, w.seq, w.ok)
		}
	}
}

func TestUnmapEpochLimit(t *testing.T) {
	r := New(outSSRC, rate)
	n := maxEpochs + 2
	for i := 0; i < n; i++ {
		src := uint32(layerA + i%2)
		r.SwitchTo(src)
		h := rtp.Header{SSRC: src, SequenceNumber: uint16(1000 + i*10)}
		if !r.Rewrite(&h, t0.Add(time.Duration(i)*time.Millisecond)) {
			t.Fatal("dropped")
		}
	}
	// Output numbers 1000..1009, one epoch each. The two oldest are forgotten.
	if _, _, ok := r.Unmap(1001); ok {
		t.Error("oldest epoch still resolvable")
	}
	ssrc, seq, ok := r.Unmap(1002)
	if !ok || ssrc != layerA || seq != 1020 {
		t.Errorf("Unmap(1002) = %d, %d, %v", ssrc, seq, ok)
	}
	ssrc, seq, ok = r.Unmap(1009)
	if !ok || ssrc != layerB || seq != 1090 {
		t.Errorf("Unmap(1009) = %d, %d, %v", ssrc, seq, ok)
	}
}

func TestZeroAllocs(t *testing.T) {
	r := New(outSSRC, rate)
	r.SwitchTo(layerA)
	b := make([]byte, 20)
	b[0] = 0x80
	h := rtp.Header{}
	n := testing.AllocsPerRun(100, func() {
		h.SSRC = layerA
		h.SequenceNumber++
		r.Rewrite(&h, t0)
		binary.BigEndian.PutUint32(b[8:], layerA)
		r.RewritePacket(b, t0)
		r.Unmap(h.SequenceNumber)
	})
	if n != 0 {
		t.Fatalf("allocs = %v", n)
	}
}

func TestLongStream(t *testing.T) {
	r := New(outSSRC, rate)
	r.SwitchTo(layerA)
	fwd := func(ssrc uint32, seq, wantOut uint16) {
		t.Helper()
		h := rtp.Header{SSRC: ssrc, SequenceNumber: seq}
		if !r.Rewrite(&h, t0) {
			t.Fatalf("ssrc %d packet %d dropped", ssrc, seq)
		}
		if h.SequenceNumber != wantOut {
			t.Fatalf("ssrc %d packet %d: out %d, want %d", ssrc, seq, h.SequenceNumber, wantOut)
		}
	}
	// Two full sequence number cycles on one source.
	for i := range 3 * 65536 {
		fwd(layerA, uint16(i), uint16(i))
	}
	// A late reordered packet deep into the epoch.
	fwd(layerA, 65530, 65530)
	// A long run after a switch, starting far from the output position.
	r.SwitchTo(layerB)
	for i := range 3 * 65536 {
		fwd(layerB, uint16(40000+i), uint16(i))
	}

	ssrc, seq, ok := r.Unmap(65535)
	if !ok || ssrc != layerB || seq != 39999 {
		t.Errorf("Unmap(65535) = %d, %d, %v", ssrc, seq, ok)
	}
	if _, _, ok := r.Unmap(65535 - settleDist); ok {
		t.Error("Unmap resolved a number outside the window")
	}

	// A short epoch after a long one, NACKs reach back into the long one.
	r.SwitchTo(layerA)
	fwd(layerA, 7, 0)
	fwd(layerA, 8, 1)
	for _, w := range []struct {
		out  uint16
		ssrc uint32
		seq  uint16
	}{
		{1, layerA, 8},
		{0, layerA, 7},
		{65535, layerB, 39999},
		{65535 - 1000, layerB, 38999},
	} {
		ssrc, seq, ok := r.Unmap(w.out)
		if !ok || ssrc != w.ssrc || seq != w.seq {
			t.Errorf("Unmap(%d) = %d, %d, %v; want %d, %d", w.out, ssrc, seq, ok, w.ssrc, w.seq)
		}
	}
	// Packets from before the switch are still dropped in the new epoch.
	h := rtp.Header{SSRC: layerA, SequenceNumber: 6}
	if r.Rewrite(&h, t0) {
		t.Error("packet before the switch forwarded")
	}
}
