package simulcast

import (
	"testing"

	"github.com/pion/rtp"
)

const (
	midExt      = 3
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

func TestIsKeyframeVP8(t *testing.T) {
	tests := []struct {
		name string
		p    []byte
		want bool
	}{
		{"key", vp8Key, true},
		{"delta", vp8Delta, false},
		{"continuation", vp8Cont, false},
		{"nonzero partition", []byte{0x11, 0x00}, false},
		{"empty", nil, false},
		{"truncated header", []byte{0x10}, false},
		{"extended 7-bit picture id", []byte{0x90, 0x80, 0x12, 0x00}, true},
		{"extended 15-bit picture id", []byte{0x90, 0x80, 0x92, 0x34, 0x00}, true},
		{"extended all fields", []byte{0x90, 0xf0, 0x12, 0x01, 0x02, 0x00}, true},
		{"extended delta", []byte{0x90, 0xf0, 0x12, 0x01, 0x02, 0x01}, false},
		{"extension truncated", []byte{0x90, 0x80}, false},
		{"extension flags only", []byte{0x90}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsKeyframe(VP8, tt.p); got != tt.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestIsKeyframeH264(t *testing.T) {
	tests := []struct {
		name string
		p    []byte
		want bool
	}{
		{"idr", h264IDR, true},
		{"sps", h264SPS, true},
		{"pps", h264Pic, false},
		{"p slice", h264P, false},
		{"fu-a idr start", h264FUS, true},
		{"fu-a idr middle", h264FUM, false},
		{"fu-a p start", h264FUP, false},
		{"stap-a with idr", stapIDR, true},
		{"stap-a without idr", stapP, false},
		{"stap-a malformed", stapBad, false},
		{"fu-a truncated", []byte{0x7c}, false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsKeyframe(H264, tt.p); got != tt.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestIsKeyframeVP9(t *testing.T) {
	tests := []struct {
		name string
		p    []byte
		want bool
	}{
		{"key no layers", []byte{0x08}, true},
		{"inter", []byte{0x48}, false},
		{"not begin", []byte{0x00}, false},
		{"key base spatial", []byte{0xa8, 0x01, 0x00}, true},
		{"key picture id 15 bit", []byte{0xa8, 0x81, 0x02, 0x00}, true},
		{"key upper spatial", []byte{0xa8, 0x01, 0x02}, false},
		{"truncated", []byte{0xa8}, false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsKeyframe(VP9, tt.p); got != tt.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestIsKeyframeAV1AndUnknown(t *testing.T) {
	if !IsKeyframe(AV1, []byte{0x08}) || IsKeyframe(AV1, []byte{0x00}) || IsKeyframe(AV1, nil) {
		t.Fatal("av1 N bit")
	}
	if IsKeyframe(0, vp8Key) {
		t.Fatal("unknown codec")
	}
}

func TestCodecFromMimeType(t *testing.T) {
	for m, want := range map[string]Codec{"video/VP8": VP8, "video/vp9": VP9, "video/H264": H264, "video/AV1": AV1} {
		if got, ok := CodecFromMimeType(m); !ok || got != want {
			t.Fatalf("%s: %v %v", m, got, ok)
		}
	}
	if _, ok := CodecFromMimeType("audio/opus"); ok {
		t.Fatal("opus")
	}
}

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

func TestResolver(t *testing.T) {
	r := NewResolver(Extensions{MID: midExt, RID: ridExt, RepairedRID: repairedExt})
	resolve := func(ssrc uint32, ext map[uint8]string) (Stream, bool) {
		t.Helper()
		return r.Resolve(&pkt(t, ssrc, ext, nil).Header)
	}
	expect := func(name string, got Stream, ok bool, want Stream) {
		t.Helper()
		if !ok || got != want {
			t.Fatalf("%s: %+v %v, want %+v", name, got, ok, want)
		}
	}

	if _, ok := resolve(1, nil); ok {
		t.Fatal("unknown ssrc resolved")
	}
	s, ok := resolve(1, map[uint8]string{midExt: "1", ridExt: "h"})
	expect("mid and rid", s, ok, Stream{MID: "1", RID: "h"})
	// Learned binding is used without the extensions.
	s, ok = resolve(1, nil)
	expect("fallback", s, ok, Stream{MID: "1", RID: "h"})
	// Repaired RID marks a retransmission stream and keeps the learned mid.
	resolve(2, map[uint8]string{midExt: "1"})
	s, ok = resolve(2, map[uint8]string{repairedExt: "h"})
	expect("repaired", s, ok, Stream{MID: "1", RID: "h", Repair: true})
	s, ok = resolve(2, nil)
	expect("repaired fallback", s, ok, Stream{MID: "1", RID: "h", Repair: true})
	// A RID rebinds the layer, a new mid also clears the RID.
	resolve(1, map[uint8]string{ridExt: "l"})
	s, ok = resolve(1, nil)
	expect("rid rebind", s, ok, Stream{MID: "1", RID: "l"})
	s, ok = resolve(1, map[uint8]string{midExt: "2"})
	expect("mid rebind", s, ok, Stream{MID: "2"})
	// The same mid keeps the RID.
	s, ok = resolve(1, map[uint8]string{ridExt: "f"})
	expect("rid after mid", s, ok, Stream{MID: "2", RID: "f"})
	s, ok = resolve(1, map[uint8]string{midExt: "2"})
	expect("same mid", s, ok, Stream{MID: "2", RID: "f"})

	r.Bind(9, Stream{MID: "0"})
	s, ok = resolve(9, nil)
	expect("bind", s, ok, Stream{MID: "0"})
	r.Forget(9)
	if _, ok := resolve(9, nil); ok {
		t.Fatal("forgotten ssrc resolved")
	}
}

func TestResolverDisabledExtensions(t *testing.T) {
	r := NewResolver(Extensions{})
	ext := map[uint8]string{midExt: "0", ridExt: "h"}
	if _, ok := r.Resolve(&pkt(t, 1, ext, nil).Header); ok {
		t.Fatal("resolved without extension ids")
	}
}
