package switcher

import (
	"testing"
	"time"

	"github.com/mengelbart/webrtc-go/media/keyframe"
	"github.com/mengelbart/webrtc-go/media/streams"
	"github.com/pion/rtp"
)

const (
	ridExt      = 4
	repairedExt = 5
)

var (
	vp8Key   = []byte{0x10, 0x00, 0x01} // S=1 PID=0, P bit 0
	vp8Delta = []byte{0x10, 0x01, 0x01} // P bit 1
	vp8Cont  = []byte{0x00, 0x00, 0x01} // S=0
	h264IDR  = []byte{0x65, 0x88}       // NAL 5
	h264P    = []byte{0x41, 0x9a}       // NAL 1
	h264SPS  = []byte{0x67, 0x42}       // NAL 7
	h264Pic  = []byte{0x68, 0xce}       // NAL 8
	h264FUS  = []byte{0x7c, 0x85, 0x01} // FU-A start, type 5
	h264FUM  = []byte{0x7c, 0x05, 0x01} // FU-A middle
	h264FUP  = []byte{0x7c, 0x81, 0x01} // FU-A start, type 1
	stapIDR  = []byte{0x18, 0, 2, 0x67, 0x42, 0, 2, 0x65, 0x88}
	stapP    = []byte{0x18, 0, 2, 0x41, 0x9a, 0, 2, 0x41, 0x9a}
	stapBad  = []byte{0x18, 0, 9, 0x65}
)

func pkt(t *testing.T, ssrc uint32, ext map[uint8]string, payload []byte) *rtp.Packet {
	t.Helper()
	p := &rtp.Packet{Header: rtp.Header{Version: 2, SSRC: ssrc}, Payload: payload}
	for id, v := range ext {
		if err := p.SetExtension(id, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

type fixedRates map[string]uint64

func (f fixedRates) Bitrate(rid string, _ time.Time) uint64 { return f[rid] }

func TestSetTargetBitrate(t *testing.T) {
	s := New(keyframe.VP8, []string{"l", "m", "h"})
	rates := fixedRates{"l": 100_000, "m": 500_000, "h": 1_500_000}
	for _, tt := range []struct {
		budget uint64
		want   string
	}{
		{10_000_000, "h"},
		{1_500_000, "h"},
		{1_000_000, "m"},
		{500_000, "m"},
		{200_000, "l"},
		{10_000, "l"},
		{0, "l"},
	} {
		if got := s.SetTargetBitrate(tt.budget, rates, time.Time{}); got != tt.want || s.Target() != tt.want {
			t.Fatalf("budget %d: got %s want %s", tt.budget, got, tt.want)
		}
	}
	// Inactive higher layers are skipped.
	if got := s.SetTargetBitrate(10_000_000, fixedRates{"l": 100_000, "m": 500_000}, time.Time{}); got != "m" {
		t.Fatalf("got %s", got)
	}
	// No data falls back to the lowest layer.
	if got := s.SetTargetBitrate(10_000_000, fixedRates{}, time.Time{}); got != "l" {
		t.Fatalf("got %s", got)
	}
}

func TestSwitcherVP8(t *testing.T) {
	s := New(keyframe.VP8, []string{"l", "h"})
	if rid, ok := s.Current(); ok || rid != "" {
		t.Fatal("current before start")
	}
	if s.Target() != "l" {
		t.Fatal("initial target")
	}
	if s.SetTarget("x") {
		t.Fatal("unknown target accepted")
	}

	// Nothing is known yet, so no keyframe can be requested.
	if _, ok := s.KeyframeNeeded(); ok {
		t.Fatal("keyframe needed before layer seen")
	}

	// Delta frames of the target layer are dropped until its keyframe.
	if r := s.Process("l", pkt(t, 10, nil, vp8Delta)); r.Forward {
		t.Fatal("forwarded delta before switch")
	}
	if ssrc, ok := s.KeyframeNeeded(); !ok || ssrc != 10 {
		t.Fatalf("keyframe needed: %d %v", ssrc, ok)
	}
	if r := s.Process("h", pkt(t, 20, nil, vp8Key)); r.Forward {
		t.Fatal("forwarded non-target layer")
	}
	r := s.Process("l", pkt(t, 10, nil, vp8Key))
	if !r.Forward || !r.Switched || r.SSRC != 10 {
		t.Fatalf("%+v", r)
	}
	if cur, ok := s.Current(); !ok || cur != "l" {
		t.Fatal("current")
	}
	if _, ok := s.KeyframeNeeded(); ok {
		t.Fatal("keyframe needed after switch")
	}
	r = s.Process("l", pkt(t, 10, nil, vp8Delta))
	if !r.Forward || r.Switched || r.SSRC != 10 {
		t.Fatalf("%+v", r)
	}

	// Switch up: keep forwarding l until h has a keyframe.
	if !s.SetTarget("h") {
		t.Fatal("set target")
	}
	if ssrc, ok := s.KeyframeNeeded(); !ok || ssrc != 20 {
		t.Fatalf("keyframe needed: %d %v", ssrc, ok)
	}
	if r = s.Process("l", pkt(t, 10, nil, vp8Delta)); !r.Forward || r.SSRC != 10 || r.Switched {
		t.Fatalf("%+v", r)
	}
	if r = s.Process("h", pkt(t, 20, nil, vp8Delta)); r.Forward {
		t.Fatal("forwarded h delta before keyframe")
	}
	if r = s.Process("h", pkt(t, 20, nil, vp8Cont)); r.Forward {
		t.Fatal("forwarded h continuation before keyframe")
	}
	r = s.Process("h", pkt(t, 20, nil, vp8Key))
	if !r.Forward || !r.Switched || r.SSRC != 20 {
		t.Fatalf("%+v", r)
	}
	// Remaining packets of the keyframe belong to the new layer, l is dropped.
	if r = s.Process("h", pkt(t, 20, nil, vp8Cont)); !r.Forward || r.Switched {
		t.Fatalf("%+v", r)
	}
	if r = s.Process("l", pkt(t, 10, nil, vp8Key)); r.Forward {
		t.Fatal("forwarded old layer after switch")
	}
	if _, ok := s.KeyframeNeeded(); ok {
		t.Fatal("keyframe needed after switch")
	}

	// Switch down needs a keyframe of the lower layer as well.
	s.SetTarget("l")
	if r = s.Process("l", pkt(t, 10, nil, vp8Delta)); r.Forward {
		t.Fatal("forwarded l delta")
	}
	if r = s.Process("h", pkt(t, 20, nil, vp8Delta)); !r.Forward || r.SSRC != 20 {
		t.Fatal("h not forwarded during pending switch down")
	}
	if ssrc, ok := s.KeyframeNeeded(); !ok || ssrc != 10 {
		t.Fatalf("%d %v", ssrc, ok)
	}
	if r = s.Process("l", pkt(t, 10, nil, vp8Key)); !r.Forward || !r.Switched || r.SSRC != 10 {
		t.Fatalf("%+v", r)
	}
}

func TestSwitcherRetargetBeforeKeyframe(t *testing.T) {
	s := New(keyframe.H264, []string{"l", "m", "h"})
	s.Process("l", pkt(t, 1, nil, h264IDR))
	s.Process("m", pkt(t, 2, nil, h264P))
	s.Process("h", pkt(t, 3, nil, h264P))
	s.SetTarget("h")
	if ssrc, _ := s.KeyframeNeeded(); ssrc != 3 {
		t.Fatalf("ssrc %d", ssrc)
	}
	// Changing the target mid-switch retargets the request, m's keyframe is ignored.
	s.SetTarget("m")
	if ssrc, _ := s.KeyframeNeeded(); ssrc != 2 {
		t.Fatalf("ssrc %d", ssrc)
	}
	if r := s.Process("h", pkt(t, 3, nil, h264IDR)); r.Forward {
		t.Fatal("old target switched")
	}
	if r := s.Process("m", pkt(t, 2, nil, h264IDR)); !r.Forward || !r.Switched {
		t.Fatal("m not selected")
	}
}

func TestSwitcherReturnToCurrentCancelsSwitch(t *testing.T) {
	s := New(keyframe.H264, []string{"l", "h"})
	s.Process("l", pkt(t, 1, nil, h264IDR))
	s.SetTarget("h")
	s.Process("h", pkt(t, 2, nil, h264P))
	if _, ok := s.KeyframeNeeded(); !ok {
		t.Fatal("pending")
	}
	s.SetTarget("l")
	if _, ok := s.KeyframeNeeded(); ok {
		t.Fatal("cancelled switch still pending")
	}
	if r := s.Process("l", pkt(t, 1, nil, h264P)); !r.Forward || r.Switched {
		t.Fatalf("%+v", r)
	}
}

func TestSwitcherH264FragmentedAndAggregated(t *testing.T) {
	s := New(keyframe.H264, []string{"l"})
	for _, p := range [][]byte{h264P, h264FUM, h264Pic, h264FUP} {
		if r := s.Process("l", pkt(t, 1, nil, p)); r.Forward {
			t.Fatalf("forwarded %x before keyframe", p)
		}
	}
	// SPS starts the switch so that the following PPS and IDR are forwarded.
	if r := s.Process("l", pkt(t, 1, nil, h264SPS)); !r.Forward || !r.Switched {
		t.Fatal("sps")
	}
	for _, p := range [][]byte{h264Pic, h264FUS, h264FUM} {
		if r := s.Process("l", pkt(t, 1, nil, p)); !r.Forward || r.Switched {
			t.Fatalf("%x not forwarded", p)
		}
	}
	s2 := New(keyframe.H264, []string{"l"})
	if r := s2.Process("l", pkt(t, 1, nil, stapIDR)); !r.Forward || !r.Switched {
		t.Fatal("stap-a")
	}
	s3 := New(keyframe.H264, []string{"l"})
	if r := s3.Process("l", pkt(t, 1, nil, h264FUS)); !r.Forward || !r.Switched {
		t.Fatal("fu-a")
	}
}

func TestSwitcherUnknownRID(t *testing.T) {
	s := New(keyframe.VP8, []string{"l"})
	if r := s.Process("x", pkt(t, 1, nil, vp8Key)); r.Forward {
		t.Fatal("unknown rid forwarded")
	}
	if _, ok := s.KeyframeNeeded(); ok {
		t.Fatal("unknown rid recorded")
	}
}

func TestSwitcherSSRCChange(t *testing.T) {
	s := New(keyframe.VP8, []string{"l", "h"})
	s.Process("l", pkt(t, 10, nil, vp8Key))
	s.SetTarget("h")
	s.Process("h", pkt(t, 20, nil, vp8Delta))
	// The publisher restarts the layer with a new SSRC.
	s.Process("h", pkt(t, 21, nil, vp8Delta))
	if ssrc, _ := s.KeyframeNeeded(); ssrc != 21 {
		t.Fatalf("ssrc %d", ssrc)
	}
}

func TestEndToEnd(t *testing.T) {
	res := streams.NewResolver(streams.Extensions{RID: ridExt, RepairedRID: repairedExt})
	rates := NewRates(time.Second)
	s := New(keyframe.VP8, []string{"l", "h"})
	t0 := time.Unix(1000, 0)

	// Layer l announces its RID once, then only sends SSRC. Layer h always carries it.
	in := []struct {
		ssrc uint32
		rid  string
		pl   []byte
	}{
		{10, "l", vp8Key}, {20, "h", vp8Key}, {10, "", vp8Delta}, {20, "", vp8Delta},
	}
	var forwarded []uint32
	for i, e := range in {
		var ext map[uint8]string
		if e.rid != "" {
			ext = map[uint8]string{ridExt: e.rid}
		}
		p := pkt(t, e.ssrc, ext, e.pl)
		now := t0.Add(time.Duration(i) * 20 * time.Millisecond)
		st, ok := res.Resolve(&p.Header)
		rid := st.RID
		if !ok {
			t.Fatalf("packet %d unresolved", i)
		}
		rates.Add(rid, p.MarshalSize(), now)
		if r := s.Process(rid, p); r.Forward {
			forwarded = append(forwarded, r.SSRC)
		}
		if i == 1 {
			s.SetTargetBitrate(1_000_000_000, rates, now)
		}
	}
	// l is forwarded from its keyframe, after the target moved to h only h's keyframe would switch,
	// which already passed, so h's later packets wait for the next keyframe.
	if len(forwarded) != 2 || forwarded[0] != 10 || forwarded[1] != 10 {
		t.Fatalf("forwarded %v", forwarded)
	}
	if ssrc, ok := s.KeyframeNeeded(); !ok || ssrc != 20 {
		t.Fatalf("keyframe needed: %d %v", ssrc, ok)
	}
}
