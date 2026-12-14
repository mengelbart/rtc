package nack

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// clock is a manually advanced fake clock.
type clock struct{ t time.Time }

func newClock() *clock { return &clock{t: time.Unix(1000, 0)} }

func (c *clock) now() time.Time { return c.t }

func (c *clock) advance(d time.Duration) time.Time {
	c.t = c.t.Add(d)
	return c.t
}

const (
	mediaSSRC = 0x1111
	rtxSSRC   = 0x2222
	mediaPT   = 96
	rtxPT     = 97
)

func mkPacket(seq uint16) *rtp.Packet {
	return &rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			PayloadType:    mediaPT,
			SequenceNumber: seq,
			Timestamp:      uint32(seq) * 3000,
			SSRC:           mediaSSRC,
			Marker:         seq%2 == 0,
		},
		Payload: []byte{byte(seq), byte(seq >> 8), 0xAA},
	}
}

func mkNack(ssrc uint32, seqs ...uint16) *rtcp.TransportLayerNack {
	return &rtcp.TransportLayerNack{
		SenderSSRC: 1,
		MediaSSRC:  ssrc,
		Nacks:      rtcp.NackPairsFromSequenceNumbers(seqs),
	}
}

func nackSeqs(n *rtcp.TransportLayerNack) []uint16 {
	var out []uint16
	for _, p := range n.Nacks {
		out = append(out, p.PacketList()...)
	}
	slices.Sort(out)
	return out
}

func TestHistoryRounding(t *testing.T) {
	if got := NewHistory(100).Cap(); got != 128 {
		t.Errorf("cap = %d, want 128", got)
	}
	if got := NewHistory(1 << 20).Cap(); got != 1<<15 {
		t.Errorf("cap = %d, want %d", got, 1<<15)
	}
	if got := NewHistory(0).Cap(); got != 1 {
		t.Errorf("cap = %d, want 1", got)
	}
}

func TestHistoryCopiesPacket(t *testing.T) {
	c := newClock()
	h := NewHistory(8)
	p := mkPacket(5)
	h.Add(p, c.now())
	p.Payload[0] = 0xFF
	got, sent, ok := h.Get(5)
	if !ok || got.Payload[0] != 5 || !sent.Equal(c.now()) {
		t.Fatalf("got %v %v %v", got, sent, ok)
	}
}

func TestHistoryEviction(t *testing.T) {
	c := newClock()
	h := NewHistory(8)
	for s := uint16(0); s < 20; s++ {
		h.Add(mkPacket(s), c.now())
	}
	for s := uint16(0); s < 12; s++ {
		if _, _, ok := h.Get(s); ok {
			t.Errorf("seq %d should be evicted", s)
		}
	}
	for s := uint16(12); s < 20; s++ {
		if _, _, ok := h.Get(s); !ok {
			t.Errorf("seq %d should be present", s)
		}
	}
	if _, _, ok := h.Get(20); ok {
		t.Error("future seq found")
	}
}

func TestHistoryWraparound(t *testing.T) {
	c := newClock()
	h := NewHistory(16)
	start := uint16(65530)
	for i := 0; i < 20; i++ {
		h.Add(mkPacket(start+uint16(i)), c.now())
	}
	// Newest is 13 after wrapping.
	for i := 4; i < 20; i++ {
		s := start + uint16(i)
		got, _, ok := h.Get(s)
		if !ok || got.SequenceNumber != s {
			t.Errorf("seq %d missing", s)
		}
	}
	if _, _, ok := h.Get(start + 3); ok {
		t.Error("evicted seq found")
	}
	if _, _, ok := h.Get(65535); !ok {
		t.Error("seq 65535 missing")
	}
}

func TestHistoryGapDoesNotServeStale(t *testing.T) {
	c := newClock()
	h := NewHistory(8)
	h.Add(mkPacket(3), c.now())
	h.Add(mkPacket(3+1000), c.now())
	if _, _, ok := h.Get(3); ok {
		t.Error("stale entry served")
	}
}

func TestHistoryGapAcrossWrapDoesNotServePreviousCycle(t *testing.T) {
	c := newClock()
	h := NewHistory(8)
	for _, seq := range []uint16{3, 20000, 40000, 60000, 4} {
		h.Add(mkPacket(seq), c.now())
	}
	if _, _, ok := h.Get(3); ok {
		t.Fatal("returned sequence 3 from the previous cycle")
	}

	c.advance(time.Millisecond)
	h.Add(mkPacket(3), c.now())
	if _, sent, ok := h.Get(3); !ok || !sent.Equal(c.now()) {
		t.Fatalf("late sequence 3 in the current cycle: sent %v, found %t", sent, ok)
	}
}

func TestHistoryOutOfWindowAddDoesNotEvict(t *testing.T) {
	c := newClock()
	h := NewHistory(8)
	h.Add(mkPacket(10), c.now())
	h.Add(mkPacket(2), c.now())
	if _, _, ok := h.Get(10); !ok {
		t.Fatal("late sequence 2 evicted sequence 10")
	}
	if _, _, ok := h.Get(2); ok {
		t.Fatal("returned out-of-window sequence 2")
	}
}

func TestHistoryOutOfOrderAdd(t *testing.T) {
	c := newClock()
	h := NewHistory(8)
	h.Add(mkPacket(10), c.now())
	h.Add(mkPacket(8), c.now())
	h.Add(mkPacket(9), c.now())
	for _, s := range []uint16{8, 9, 10} {
		if _, _, ok := h.Get(s); !ok {
			t.Errorf("seq %d missing", s)
		}
	}
}

func TestRTXRoundTrip(t *testing.T) {
	orig := mkPacket(65535)
	orig.CSRC = []uint32{7, 8}
	rtx := EncapsulateRTX(orig, rtxSSRC, rtxPT, 42)
	if rtx.SSRC != rtxSSRC || rtx.PayloadType != rtxPT || rtx.SequenceNumber != 42 ||
		rtx.Timestamp != orig.Timestamp || rtx.Marker != orig.Marker {
		t.Fatalf("bad rtx header %+v", rtx.Header)
	}
	if !bytes.Equal(rtx.Payload[:2], []byte{0xFF, 0xFF}) || !bytes.Equal(rtx.Payload[2:], orig.Payload) {
		t.Fatalf("bad rtx payload %x", rtx.Payload)
	}
	raw, err := rtx.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var parsed rtp.Packet
	if err := parsed.Unmarshal(raw); err != nil {
		t.Fatal(err)
	}
	got, err := DecapsulateRTX(&parsed, mediaSSRC, mediaPT)
	if err != nil {
		t.Fatal(err)
	}
	if got.SSRC != mediaSSRC || got.PayloadType != mediaPT || got.SequenceNumber != 65535 ||
		got.Timestamp != orig.Timestamp || got.Marker != orig.Marker ||
		!bytes.Equal(got.Payload, orig.Payload) || !slices.Equal(got.CSRC, orig.CSRC) {
		t.Fatalf("round trip mismatch: %+v", got)
	}
}

func TestDecapsulateRTXShort(t *testing.T) {
	_, err := DecapsulateRTX(&rtp.Packet{Payload: []byte{1}}, 1, 1)
	if err != ErrShortRTX {
		t.Fatalf("err = %v", err)
	}
	got, err := DecapsulateRTX(&rtp.Packet{Payload: []byte{0, 9}}, 1, 1)
	if err != nil || got.SequenceNumber != 9 || len(got.Payload) != 0 {
		t.Fatalf("got %+v err %v", got, err)
	}
}

func TestDecapsulateRTXCopiesPayload(t *testing.T) {
	rtx := &rtp.Packet{Payload: []byte{0, 1, 5, 6}}
	got, _ := DecapsulateRTX(rtx, 1, 1)
	rtx.Payload[2] = 0
	if got.Payload[0] != 5 {
		t.Error("payload aliases input")
	}
}

func TestResponderRTX(t *testing.T) {
	c := newClock()
	r := NewResponder(ResponderConfig{SSRC: mediaSSRC, RTX: &RTX{SSRC: rtxSSRC, PayloadType: rtxPT}, HistorySize: 64})
	r.SetRTXSequenceNumber(65535)
	for s := uint16(0); s < 10; s++ {
		r.Record(mkPacket(s), c.now())
	}
	out := r.HandleNACK(mkNack(mediaSSRC, 2, 4, 5, 99), 0, c.advance(time.Millisecond))
	if len(out) != 3 {
		t.Fatalf("got %d packets, want 3", len(out))
	}
	wantOSN := []uint16{2, 4, 5}
	wantSeq := []uint16{65535, 0, 1}
	for i, p := range out {
		if p.SSRC != rtxSSRC || p.PayloadType != rtxPT || p.SequenceNumber != wantSeq[i] {
			t.Errorf("packet %d header %+v", i, p.Header)
		}
		orig, err := DecapsulateRTX(p, mediaSSRC, mediaPT)
		if err != nil || orig.SequenceNumber != wantOSN[i] || !bytes.Equal(orig.Payload, mkPacket(wantOSN[i]).Payload) {
			t.Errorf("packet %d decap %+v err %v", i, orig, err)
		}
	}
}

func TestResponderPlain(t *testing.T) {
	c := newClock()
	r := NewResponder(ResponderConfig{SSRC: mediaSSRC})
	r.Record(mkPacket(7), c.now())
	out := r.HandleNACK(mkNack(mediaSSRC, 7), 0, c.now())
	if len(out) != 1 || out[0].SSRC != mediaSSRC || out[0].SequenceNumber != 7 || out[0].PayloadType != mediaPT {
		t.Fatalf("got %+v", out)
	}
	out[0].Payload[0] = 0xEE
	again := r.HandleNACK(mkNack(mediaSSRC, 7), 0, c.now())
	if again[0].Payload[0] != 7 {
		t.Error("history modified through returned packet")
	}
}

func TestResponderIgnoresOtherSSRC(t *testing.T) {
	c := newClock()
	r := NewResponder(ResponderConfig{SSRC: mediaSSRC})
	other := mkPacket(1)
	other.SSRC = 0x9999
	r.Record(other, c.now())
	r.Record(mkPacket(2), c.now())
	if out := r.HandleNACK(mkNack(0x9999, 1), 0, c.now()); out != nil {
		t.Error("answered foreign ssrc")
	}
	if out := r.HandleNACK(mkNack(mediaSSRC, 1), 0, c.now()); len(out) != 0 {
		t.Error("recorded foreign packet")
	}
}

func TestResponderRateLimit(t *testing.T) {
	c := newClock()
	r := NewResponder(ResponderConfig{SSRC: mediaSSRC})
	r.Record(mkPacket(1), c.now())
	rtt := 50 * time.Millisecond
	if n := len(r.HandleNACK(mkNack(mediaSSRC, 1), rtt, c.now())); n != 1 {
		t.Fatalf("first: %d", n)
	}
	if n := len(r.HandleNACK(mkNack(mediaSSRC, 1), rtt, c.advance(49*time.Millisecond))); n != 0 {
		t.Fatalf("too soon: %d", n)
	}
	if n := len(r.HandleNACK(mkNack(mediaSSRC, 1), rtt, c.advance(time.Millisecond))); n != 1 {
		t.Fatalf("after rtt: %d", n)
	}
}

func TestResponderMaxAge(t *testing.T) {
	c := newClock()
	r := NewResponder(ResponderConfig{SSRC: mediaSSRC, MaxAge: time.Second})
	r.Record(mkPacket(1), c.now())
	c.advance(500 * time.Millisecond)
	r.Record(mkPacket(2), c.now())
	c.advance(600 * time.Millisecond)
	out := r.HandleNACK(mkNack(mediaSSRC, 1, 2), 0, c.now())
	if len(out) != 1 || out[0].SequenceNumber != 2 {
		t.Fatalf("got %+v", out)
	}
}

func TestResponderWraparoundNack(t *testing.T) {
	c := newClock()
	r := NewResponder(ResponderConfig{SSRC: mediaSSRC, HistorySize: 32})
	for i := 0; i < 20; i++ {
		r.Record(mkPacket(65530+uint16(i)), c.now())
	}
	out := r.HandleNACK(mkNack(mediaSSRC, 65534, 65535, 0, 1), 0, c.now())
	var got []uint16
	for _, p := range out {
		got = append(got, p.SequenceNumber)
	}
	slices.Sort(got)
	if !slices.Equal(got, []uint16{0, 1, 65534, 65535}) {
		t.Fatalf("got %v", got)
	}
}

func TestResponderEvictedNotAnswered(t *testing.T) {
	c := newClock()
	r := NewResponder(ResponderConfig{SSRC: mediaSSRC, HistorySize: 8})
	for s := uint16(0); s < 30; s++ {
		r.Record(mkPacket(s), c.now())
	}
	if out := r.HandleNACK(mkNack(mediaSSRC, 3, 29), 0, c.now()); len(out) != 1 || out[0].SequenceNumber != 29 {
		t.Fatalf("got %+v", out)
	}
}

func newGen(cfg GeneratorConfig) *Generator {
	cfg.SenderSSRC = 1
	cfg.MediaSSRC = mediaSSRC
	return NewGenerator(cfg)
}

func TestGeneratorNoLoss(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{})
	for s := uint16(100); s < 110; s++ {
		g.OnPacket(s, c.now())
	}
	if g.Generate(c.now()) != nil || g.Missing() != 0 {
		t.Error("unexpected nack")
	}
	if _, ok := g.Next(); ok {
		t.Error("unexpected next")
	}
}

func TestGeneratorGapAndRecovery(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{})
	g.OnPacket(10, c.now())
	g.OnPacket(14, c.now())
	if g.Missing() != 3 {
		t.Fatalf("missing = %d", g.Missing())
	}
	if next, ok := g.Next(); !ok || !next.Equal(c.now()) {
		t.Fatalf("next = %v %v", next, ok)
	}
	n := g.Generate(c.now())
	if n == nil || n.SenderSSRC != 1 || n.MediaSSRC != mediaSSRC || !slices.Equal(nackSeqs(n), []uint16{11, 12, 13}) {
		t.Fatalf("nack = %+v", n)
	}
	if !g.OnPacket(12, c.advance(time.Millisecond)) {
		t.Error("late packet rejected")
	}
	if g.OnPacket(12, c.now()) {
		t.Error("duplicate accepted")
	}
	if g.Missing() != 2 {
		t.Fatalf("missing = %d", g.Missing())
	}
	if g.Generate(c.now()) != nil {
		t.Error("nack before interval")
	}
	n = g.Generate(c.advance(20 * time.Millisecond))
	if n == nil || !slices.Equal(nackSeqs(n), []uint16{11, 13}) {
		t.Fatalf("nack = %+v", n)
	}
}

func TestGeneratorReorderDelay(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{ReorderDelay: 10 * time.Millisecond})
	g.OnPacket(1, c.now())
	g.OnPacket(3, c.now())
	if g.Generate(c.now()) != nil {
		t.Error("nack inside reorder delay")
	}
	next, ok := g.Next()
	if !ok || next.Sub(c.now()) != 10*time.Millisecond {
		t.Fatalf("next = %v %v", next, ok)
	}
	g.OnPacket(2, c.advance(5*time.Millisecond))
	if _, ok := g.Next(); ok {
		t.Error("pending after reorder resolved")
	}
	if g.Generate(c.advance(20*time.Millisecond)) != nil {
		t.Error("nack for reordered packet")
	}
}

func TestGeneratorRetryLimitAndSpacing(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{MaxRetries: 3, MinInterval: 10 * time.Millisecond})
	g.OnPacket(1, c.now())
	g.OnPacket(3, c.now())
	sent := 0
	for i := 0; i < 20; i++ {
		if n := g.Generate(c.now()); n != nil {
			sent++
		}
		next, ok := g.Next()
		if !ok {
			break
		}
		if next.Before(c.now()) {
			t.Fatalf("next in the past")
		}
		c.advance(next.Sub(c.now()))
	}
	if sent != 3 {
		t.Fatalf("sent %d nacks, want 3", sent)
	}
	if g.Generate(c.advance(time.Second)) != nil || g.Missing() != 0 {
		t.Error("gap kept after retry limit")
	}
}

func TestGeneratorSpacingFollowsRTT(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{MinInterval: 10 * time.Millisecond})
	g.SetRTT(80 * time.Millisecond)
	g.OnPacket(1, c.now())
	g.OnPacket(3, c.now())
	g.Generate(c.now())
	next, ok := g.Next()
	if !ok || next.Sub(c.now()) != 80*time.Millisecond {
		t.Fatalf("next = %v", next.Sub(c.now()))
	}
	if g.Generate(c.advance(79*time.Millisecond)) != nil {
		t.Error("nack before rtt")
	}
	if g.Generate(c.advance(time.Millisecond)) == nil {
		t.Error("no nack after rtt")
	}
}

func TestGeneratorWraparound(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{})
	g.OnPacket(65533, c.now())
	g.OnPacket(2, c.now())
	n := g.Generate(c.now())
	if n == nil || !slices.Equal(nackSeqs(n), []uint16{0, 1, 65534, 65535}) {
		t.Fatalf("nack = %+v", n)
	}
	g.OnPacket(65535, c.now())
	g.OnPacket(0, c.now())
	n = g.Generate(c.advance(time.Second))
	if n == nil || !slices.Equal(nackSeqs(n), []uint16{1, 65534}) {
		t.Fatalf("nack = %+v", n)
	}
}

func TestGeneratorReordering(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{ReorderDelay: 5 * time.Millisecond})
	for _, s := range []uint16{1, 4, 3, 2, 5, 7, 6} {
		g.OnPacket(s, c.now())
	}
	if g.Missing() != 0 {
		t.Fatalf("missing = %d", g.Missing())
	}
	if g.Generate(c.advance(time.Second)) != nil {
		t.Error("nack for fully reordered stream")
	}
}

func TestGeneratorWindow(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{Window: 10})
	g.OnPacket(0, c.now())
	g.OnPacket(5, c.now())
	g.OnPacket(14, c.now())
	// Seqs 1..3 are more than 10 behind and dropped, 4 and 6..13 remain.
	n := g.Generate(c.now())
	want := []uint16{4, 6, 7, 8, 9, 10, 11, 12, 13}
	if n == nil || !slices.Equal(nackSeqs(n), want) {
		t.Fatalf("nack = %v", nackSeqs(n))
	}
	if g.OnPacket(2, c.now()) {
		t.Error("packet behind window accepted")
	}
	// A forward jump beyond the window resets tracking.
	g.OnPacket(500, c.now())
	if g.Missing() != 0 {
		t.Errorf("missing = %d after jump", g.Missing())
	}
}

func TestGeneratorLargeNackSplitsIntoPairs(t *testing.T) {
	c := newClock()
	g := newGen(GeneratorConfig{})
	g.OnPacket(0, c.now())
	g.OnPacket(41, c.now())
	n := g.Generate(c.now())
	if n == nil || len(nackSeqs(n)) != 40 || len(n.Nacks) < 3 {
		t.Fatalf("nack = %+v", n)
	}
	raw, err := n.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var parsed rtcp.TransportLayerNack
	if err := parsed.Unmarshal(raw); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(nackSeqs(&parsed), nackSeqs(n)) {
		t.Error("marshal round trip mismatch")
	}
}

// TestEndToEnd drops packets between a Responder and a Generator and checks
// that RTX recovers all of them.
func TestEndToEnd(t *testing.T) {
	c := newClock()
	r := NewResponder(ResponderConfig{SSRC: mediaSSRC, RTX: &RTX{SSRC: rtxSSRC, PayloadType: rtxPT}, HistorySize: 128})
	g := newGen(GeneratorConfig{})
	received := map[uint16]bool{}
	deliver := func(p *rtp.Packet) {
		if p.SSRC == rtxSSRC {
			var err error
			if p, err = DecapsulateRTX(p, mediaSSRC, mediaPT); err != nil {
				t.Fatal(err)
			}
		}
		g.OnPacket(p.SequenceNumber, c.now())
		received[p.SequenceNumber] = true
	}
	drop := map[uint16]bool{65533: true, 65535: true, 2: true}
	for i := 0; i < 10; i++ {
		s := 65530 + uint16(i)
		p := mkPacket(s)
		r.Record(p, c.now())
		if !drop[s] {
			deliver(p)
		}
		c.advance(5 * time.Millisecond)
	}
	for i := 0; i < 5 && g.Missing() > 0; i++ {
		if n := g.Generate(c.now()); n != nil {
			for _, p := range r.HandleNACK(n, 0, c.now()) {
				deliver(p)
			}
		}
		c.advance(20 * time.Millisecond)
	}
	for i := 0; i < 10; i++ {
		if s := 65530 + uint16(i); !received[s] {
			t.Errorf("seq %d not recovered", s)
		}
	}
}
