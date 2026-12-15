package feedback

import (
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const extID = 5

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 123_000, time.UTC)

func newRecorder(t *testing.T, mod func(*Config)) *Recorder {
	t.Helper()
	cfg := Config{ExtensionID: extID, SenderSSRC: 7}
	if mod != nil {
		mod(&cfg)
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func packet(t *testing.T, ssrc uint32, rtpSeq, twcc uint16) []byte {
	t.Helper()
	p := rtp.Packet{Header: rtp.Header{Version: 2, SSRC: ssrc, SequenceNumber: rtpSeq, PayloadType: 96}, Payload: []byte{1, 2, 3}}
	if err := p.Header.SetExtension(extID, []byte{byte(twcc >> 8), byte(twcc)}); err != nil {
		t.Fatal(err)
	}
	b, err := p.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rec(t *testing.T, r *Recorder, twcc uint16, at time.Time) {
	t.Helper()
	if err := r.Record(packet(t, 1000, twcc+100, twcc), at, 0); err != nil {
		t.Fatal(err)
	}
}

// arrival is a decoded report entry.
type arrival struct {
	seq      int64
	received bool
	at       time.Time
}

// decode marshals and unmarshals the report and expands it into one entry per status symbol.
func decode(t *testing.T, p rtcp.Packet) (*rtcp.TransportLayerCC, []arrival) {
	t.Helper()
	raw, err := p.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw)%4 != 0 {
		t.Fatalf("size %d not a multiple of 4", len(raw))
	}
	var fb rtcp.TransportLayerCC
	if err := fb.Unmarshal(raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var syms []uint16
	for _, c := range fb.PacketChunks {
		switch c := c.(type) {
		case *rtcp.RunLengthChunk:
			for range c.RunLength {
				syms = append(syms, c.PacketStatusSymbol)
			}
		case *rtcp.StatusVectorChunk:
			syms = append(syms, c.SymbolList...)
		}
	}
	if len(syms) < int(fb.PacketStatusCount) {
		t.Fatalf("chunks cover %d symbols, count %d", len(syms), fb.PacketStatusCount)
	}
	syms = syms[:fb.PacketStatusCount]
	ref := time.UnixMicro(int64(fb.ReferenceTime) * refUnit)
	var out []arrival
	cur := time.Duration(0)
	di := 0
	for i, s := range syms {
		a := arrival{seq: int64(fb.BaseSequenceNumber) + int64(i)}
		if s != rtcp.TypeTCCPacketNotReceived {
			cur += time.Duration(fb.RecvDeltas[di].Delta) * time.Microsecond
			di++
			a.received, a.at = true, ref.Add(cur)
		}
		out = append(out, a)
	}
	if di != len(fb.RecvDeltas) {
		t.Fatalf("used %d of %d deltas", di, len(fb.RecvDeltas))
	}
	return &fb, out
}

// near compares times modulo the 24 bit reference time wrap and within the delta resolution.
func near(a, b time.Time) bool {
	const period = (1 << 24) * refUnit * time.Microsecond
	d := (a.Sub(b)%period + period) % period
	if d > period/2 {
		d -= period
	}
	return d > -deltaUnit*time.Microsecond && d < deltaUnit*time.Microsecond
}

func TestInOrderReport(t *testing.T) {
	r := newRecorder(t, nil)
	if !r.Next().IsZero() || r.Poll(t0) != nil {
		t.Fatal("empty recorder has a report due")
	}
	want := map[int64]time.Time{}
	for i := range 20 {
		at := t0.Add(time.Duration(i) * 3 * time.Millisecond)
		rec(t, r, uint16(100+i), at)
		want[int64(100+i)] = at
	}
	if got, exp := r.Next(), t0.Add(DefaultInterval); !got.Equal(exp) {
		t.Fatalf("next %v, want %v", got, exp)
	}
	if r.Poll(t0.Add(DefaultInterval-time.Microsecond)) != nil {
		t.Fatal("report before due time")
	}
	pkts := r.Poll(t0.Add(DefaultInterval))
	if len(pkts) != 1 || r.Pending() != 0 || !r.Next().IsZero() {
		t.Fatalf("got %d reports, %d pending", len(pkts), r.Pending())
	}
	fb, entries := decode(t, pkts[0])
	if fb.SenderSSRC != 7 || fb.MediaSSRC != 1000 || fb.BaseSequenceNumber != 100 || fb.FbPktCount != 0 || len(entries) != 20 {
		t.Fatalf("header %+v", fb)
	}
	for _, e := range entries {
		if !e.received || !near(e.at, want[e.seq]) {
			t.Errorf("seq %d: %+v, want %v", e.seq, e, want[e.seq])
		}
	}
}

func TestLossUsesRunLength(t *testing.T) {
	r := newRecorder(t, nil)
	rec(t, r, 10, t0)
	rec(t, r, 11, t0.Add(time.Millisecond))
	rec(t, r, 1011, t0.Add(2*time.Millisecond))
	pkts := r.Flush()
	if len(pkts) != 1 {
		t.Fatalf("got %d reports", len(pkts))
	}
	fb, entries := decode(t, pkts[0])
	if len(entries) != 1002 || len(fb.PacketChunks) > 3 {
		t.Fatalf("%d entries, %d chunks", len(entries), len(fb.PacketChunks))
	}
	for _, e := range entries {
		if lost := e.seq > 11 && e.seq < 1011; e.received == lost {
			t.Fatalf("seq %d received=%v", e.seq, e.received)
		}
	}
}

func TestReorderingAndWraparound(t *testing.T) {
	r := newRecorder(t, nil)
	order := []uint16{65533, 65534, 0, 65535, 2, 1, 4}
	times := map[int64]time.Time{}
	for i, s := range order {
		at := t0.Add(time.Duration(i) * 400 * time.Microsecond)
		rec(t, r, s, at)
		u := int64(s)
		if s < 100 {
			u += 1 << 16
		}
		times[u] = at
	}
	pkts := r.Flush()
	if len(pkts) != 1 {
		t.Fatalf("got %d reports", len(pkts))
	}
	fb, entries := decode(t, pkts[0])
	if fb.BaseSequenceNumber != 65533 || len(entries) != 8 {
		t.Fatalf("base %d, %d entries", fb.BaseSequenceNumber, len(entries))
	}
	for _, e := range entries {
		k := e.seq
		at, ok := times[k]
		if e.received != ok || (ok && !near(e.at, at)) {
			t.Errorf("entry %+v, want received=%v at %v", e, ok, at)
		}
	}
	negative := false
	for _, d := range fb.RecvDeltas {
		negative = negative || d.Delta < 0
	}
	if !negative {
		t.Error("reordering produced no negative delta")
	}
}

func TestLatePacketReportedAlone(t *testing.T) {
	r := newRecorder(t, nil)
	for _, s := range []uint16{1, 2, 4, 5} {
		rec(t, r, s, t0.Add(time.Duration(s)*time.Millisecond))
	}
	first := r.Flush()
	rec(t, r, 3, t0.Add(50*time.Millisecond))
	rec(t, r, 7, t0.Add(51*time.Millisecond))
	second := r.Flush()
	if len(first) != 1 || len(second) != 2 {
		t.Fatalf("got %d and %d reports", len(first), len(second))
	}
	fb, entries := decode(t, second[0])
	if fb.BaseSequenceNumber != 3 || len(entries) != 1 || !entries[0].received || fb.FbPktCount != 1 {
		t.Fatalf("late report %+v %+v", fb, entries)
	}
	fb, entries = decode(t, second[1])
	if fb.BaseSequenceNumber != 6 || len(entries) != 2 || entries[0].received || !entries[1].received || fb.FbPktCount != 2 {
		t.Fatalf("report %+v %+v", fb, entries)
	}
}

func TestLateReportsDoNotMarkGapsAsLost(t *testing.T) {
	r := newRecorder(t, nil)
	for _, seq := range []uint16{1, 2, 4, 5, 6, 7, 8, 9, 11} {
		rec(t, r, seq, t0.Add(time.Duration(seq)*time.Millisecond))
	}
	r.Flush()
	lateAt := t0.Add(DefaultInterval)
	rec(t, r, 3, lateAt)
	rec(t, r, 10, lateAt.Add(time.Millisecond))

	pkts := r.Flush()
	if len(pkts) != 2 {
		t.Fatalf("got %d late reports, want 2", len(pkts))
	}
	for i, seq := range []uint16{3, 10} {
		fb, entries := decode(t, pkts[i])
		if fb.BaseSequenceNumber != seq || len(entries) != 1 || !entries[0].received {
			t.Errorf("base %d, entries %+v, want only sequence %d received", fb.BaseSequenceNumber, entries, seq)
		}
	}
}

func TestConsecutiveLatePacketsShareReport(t *testing.T) {
	r := newRecorder(t, nil)
	rec(t, r, 1, t0)
	rec(t, r, 4, t0.Add(time.Millisecond))
	r.Flush()
	lateAt := t0.Add(DefaultInterval)
	rec(t, r, 2, lateAt)
	rec(t, r, 3, lateAt.Add(time.Millisecond))

	pkts := r.Flush()
	if len(pkts) != 1 {
		t.Fatalf("got %d late reports, want 1", len(pkts))
	}
	fb, entries := decode(t, pkts[0])
	if fb.BaseSequenceNumber != 2 || len(entries) != 2 || !entries[0].received || !entries[1].received {
		t.Errorf("base %d, entries %+v, want sequences 2 and 3 received", fb.BaseSequenceNumber, entries)
	}
}

func TestLossBetweenReports(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first uint16
	}{
		{name: "in order", first: 1},
		{name: "wraparound", first: 65534},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecorder(t, nil)
			rec(t, r, tc.first, t0)
			r.Flush()
			at := t0.Add(DefaultInterval)
			rec(t, r, tc.first+2, at)
			pkts := r.Poll(at.Add(DefaultInterval))
			if len(pkts) != 1 {
				t.Fatalf("got %d reports, want 1", len(pkts))
			}
			fb, entries := decode(t, pkts[0])
			if fb.BaseSequenceNumber != tc.first+1 || len(entries) != 2 ||
				entries[0].received || !entries[1].received || !near(entries[1].at, at) {
				t.Fatalf("base %d, entries %+v", fb.BaseSequenceNumber, entries)
			}
		})
	}
}

func TestLeadingLossSplitsAtSizeLimit(t *testing.T) {
	r := newRecorder(t, func(c *Config) { c.MaxSize = 24 })
	rec(t, r, 1, t0)
	r.Flush()
	rec(t, r, 20, t0.Add(time.Millisecond))
	pkts := r.Flush()
	if len(pkts) != 2 {
		t.Fatalf("got %d reports, want 2", len(pkts))
	}
	fb, entries := decode(t, pkts[0])
	if fb.BaseSequenceNumber != 2 || len(entries) != 18 || fb.MarshalSize() > 24 {
		t.Fatalf("base %d, %d entries, size %d", fb.BaseSequenceNumber, len(entries), fb.MarshalSize())
	}
	for _, e := range entries {
		if e.received {
			t.Errorf("seq %d reported received", e.seq)
		}
	}
	fb, entries = decode(t, pkts[1])
	if fb.BaseSequenceNumber != 20 || len(entries) != 1 || !entries[0].received || fb.MarshalSize() > 24 {
		t.Fatalf("base %d, entries %+v, size %d", fb.BaseSequenceNumber, entries, fb.MarshalSize())
	}
}

func TestLeadingLossStatusLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gap      uint16
		wantBase uint16
		wantSize int
	}{
		{name: "fits", gap: 8191, wantBase: 2, wantSize: 8192},
		{name: "at limit", gap: 8192, wantBase: 8194, wantSize: 1},
		{name: "above limit", gap: 8193, wantBase: 8195, wantSize: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecorder(t, nil)
			rec(t, r, 1, t0)
			r.Flush()
			rec(t, r, 2+tc.gap, t0.Add(time.Millisecond))
			pkts := r.Flush()
			if len(pkts) != 1 {
				t.Fatalf("got %d reports, want 1", len(pkts))
			}
			fb, entries := decode(t, pkts[0])
			if fb.BaseSequenceNumber != tc.wantBase || len(entries) != tc.wantSize {
				t.Fatalf("base %d, %d statuses, want base %d, %d statuses", fb.BaseSequenceNumber, len(entries), tc.wantBase, tc.wantSize)
			}
			for i, e := range entries {
				if e.received != (i == len(entries)-1) {
					t.Fatalf("seq %d reported received=%t", e.seq, e.received)
				}
			}
		})
	}
}

func TestDuplicateKeepsFirstArrival(t *testing.T) {
	r := newRecorder(t, nil)
	rec(t, r, 1, t0)
	rec(t, r, 1, t0.Add(time.Second))
	rec(t, r, 2, t0.Add(time.Millisecond))
	_, entries := decode(t, r.Flush()[0])
	if len(entries) != 2 || !near(entries[0].at, t0) {
		t.Fatalf("entries %+v", entries)
	}
}

func TestDueEarlyWhenBacklogged(t *testing.T) {
	r := newRecorder(t, func(c *Config) { c.MaxPackets = 10 })
	rec(t, r, 1, t0)
	rec(t, r, 2, t0.Add(time.Millisecond))
	if got := r.Next(); !got.Equal(t0.Add(DefaultInterval)) {
		t.Fatalf("next %v", got)
	}
	rec(t, r, 12, t0.Add(2*time.Millisecond))
	if got := r.Next(); !got.Equal(t0) {
		t.Fatalf("sequence gap did not make the report due: %v", got)
	}
	if len(r.Poll(t0)) != 1 {
		t.Fatal("no report")
	}
}

func TestDueEarlyAfterLeadingLoss(t *testing.T) {
	r := newRecorder(t, func(c *Config) { c.MaxPackets = 10 })
	rec(t, r, 1, t0)
	r.Flush()
	at := t0.Add(time.Millisecond)
	rec(t, r, 11, at)
	if got := r.Next(); !got.Equal(at) {
		t.Fatalf("next %v, want %v", got, at)
	}
	if pkts := r.Poll(at); len(pkts) != 1 {
		t.Fatalf("got %d reports, want 1", len(pkts))
	}
}

func TestLargeDeltaAndSplit(t *testing.T) {
	r := newRecorder(t, nil)
	rec(t, r, 1, t0)
	rec(t, r, 2, t0.Add(100*time.Millisecond))
	rec(t, r, 4, t0.Add(20*time.Second))
	pkts := r.Flush()
	if len(pkts) != 2 {
		t.Fatalf("got %d reports, want a split before the 20 s delta", len(pkts))
	}
	fb, entries := decode(t, pkts[0])
	if len(entries) != 2 || fb.RecvDeltas[1].Type != rtcp.TypeTCCPacketReceivedLargeDelta {
		t.Fatalf("first report %+v", fb)
	}
	fb, entries = decode(t, pkts[1])
	if fb.BaseSequenceNumber != 3 || len(entries) != 2 || entries[0].received ||
		!entries[1].received || !near(entries[1].at, t0.Add(20*time.Second)) {
		t.Fatalf("second report %+v", entries)
	}
}

func TestMaxSizeSplit(t *testing.T) {
	r := newRecorder(t, func(c *Config) { c.MaxSize = 100; c.MaxPackets = 1 << 20 })
	for i := range 300 {
		rec(t, r, uint16(i), t0.Add(time.Duration(i)*time.Millisecond))
	}
	pkts := r.Flush()
	if len(pkts) < 3 {
		t.Fatalf("got %d reports", len(pkts))
	}
	next := int64(0)
	for _, p := range pkts {
		if raw, _ := p.Marshal(); len(raw) > 100 {
			t.Errorf("report of %d bytes", len(raw))
		}
		_, entries := decode(t, p)
		if entries[0].seq != next {
			t.Fatalf("report starts at %d, want %d", entries[0].seq, next)
		}
		next += int64(len(entries))
	}
	if next != 300 {
		t.Fatalf("reports cover %d packets", next)
	}
}

func TestMaxSizeIncludesPadding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		maxSize int
		lastSeq uint16
		lastAt  time.Duration
	}{
		{name: "padding", maxSize: 25, lastSeq: 3, lastAt: 2 * time.Millisecond},
		{name: "chunk estimate", maxSize: 28, lastSeq: 22, lastAt: 70 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecorder(t, func(c *Config) { c.MaxSize = tc.maxSize })
			rec(t, r, 1, t0)
			rec(t, r, 2, t0.Add(time.Millisecond))
			rec(t, r, tc.lastSeq, t0.Add(tc.lastAt))

			next := int64(1)
			for _, p := range r.Flush() {
				fb, entries := decode(t, p)
				if got := fb.MarshalSize(); got > tc.maxSize {
					t.Errorf("report size %d exceeds %d", got, tc.maxSize)
				}
				for _, e := range entries {
					wantReceived := next <= 2 || next == int64(tc.lastSeq)
					if e.seq != next || e.received != wantReceived {
						t.Fatalf("entry %+v, want sequence %d and received=%v", e, next, wantReceived)
					}
					next++
				}
			}
			if next != int64(tc.lastSeq)+1 {
				t.Fatalf("reports end at %d, want %d", next-1, tc.lastSeq)
			}
		})
	}
}

func TestMaxSizeMinimum(t *testing.T) {
	for _, size := range []int{-1, 23} {
		if _, err := New(Config{ExtensionID: extID, MaxSize: size}); err == nil {
			t.Errorf("New accepted MaxSize %d", size)
		}
	}
}

func TestRandomReportsCoverAllPackets(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	r := newRecorder(t, func(c *Config) { c.MaxSize = 200 })
	want := map[int64]time.Time{}
	var at time.Time
	var batch []uint16
	seq := uint16(65000)
	got := map[int64]time.Time{}
	reported := map[int64]bool{}
	check := func(pkts []rtcp.Packet) {
		for _, p := range pkts {
			_, entries := decode(t, p)
			for _, e := range entries {
				if !e.received {
					continue
				}
				k := e.seq % 65536
				if k < 30000 {
					k += 65536
				}
				if reported[k] {
					t.Fatalf("seq %d reported twice", k)
				}
				reported[k] = true
				got[k] = e.at
			}
		}
	}
	for round := range 60 {
		batch = batch[:0]
		for range 40 {
			seq += 1 + uint16(rng.IntN(3)/2)
			if rng.IntN(10) > 0 {
				batch = append(batch, seq)
			}
		}
		rng.Shuffle(len(batch), func(i, j int) {
			if j-i < 4 {
				batch[i], batch[j] = batch[j], batch[i]
			}
		})
		for _, s := range batch {
			at = t0.Add(time.Duration(round)*100*time.Millisecond + time.Duration(rng.IntN(90_000))*time.Microsecond)
			u := int64(s)
			if s < 30000 {
				u += 1 << 16
			}
			if _, dup := want[u]; dup {
				continue
			}
			want[u] = at
			rec(t, r, s, at)
		}
		check(r.Poll(t0.Add(time.Duration(round+1) * 100 * time.Millisecond)))
	}
	check(r.Flush())
	for u, at := range want {
		if g, ok := got[u]; !ok || !near(g, at) {
			t.Fatalf("seq %d: reported %v ok=%v, want %v", u, g, ok, at)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%d packets reported, %d recorded", len(got), len(want))
	}
}

func TestRecordErrors(t *testing.T) {
	r := newRecorder(t, nil)
	p := rtp.Packet{Header: rtp.Header{Version: 2, SSRC: 1}, Payload: []byte{1}}
	b, _ := p.Marshal()
	if err := r.Record(b, t0, 0); !errors.Is(err, ErrNoExtension) {
		t.Fatalf("got %v", err)
	}
	if err := r.Record([]byte{1, 2}, t0, 0); err == nil {
		t.Fatal("short packet accepted")
	}
	if r.Pending() != 0 {
		t.Fatal("rejected packet recorded")
	}
}

func TestNewValidates(t *testing.T) {
	for _, cfg := range []Config{{ExtensionID: 0}, {ExtensionID: 15}, {Format: Format(9), ExtensionID: 1}} {
		if _, err := New(cfg); err == nil {
			t.Errorf("config %+v accepted", cfg)
		}
	}
}
