package simulcast

import (
	"testing"
	"time"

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
	r := NewResolver(ridExt, repairedExt)

	if _, _, ok := r.Resolve(&pkt(t, 1, nil, nil).Header); ok {
		t.Fatal("unknown ssrc resolved")
	}
	rid, repair, ok := r.Resolve(&pkt(t, 1, map[uint8]string{ridExt: "h"}, nil).Header)
	if !ok || rid != "h" || repair {
		t.Fatalf("%q %v %v", rid, repair, ok)
	}
	// Learned binding is used without the extension.
	rid, repair, ok = r.Resolve(&pkt(t, 1, nil, nil).Header)
	if !ok || rid != "h" || repair {
		t.Fatalf("fallback: %q %v %v", rid, repair, ok)
	}
	// Repaired RID marks a retransmission stream.
	rid, repair, ok = r.Resolve(&pkt(t, 2, map[uint8]string{repairedExt: "h"}, nil).Header)
	if !ok || rid != "h" || !repair {
		t.Fatalf("repaired: %q %v %v", rid, repair, ok)
	}
	rid, repair, ok = r.Resolve(&pkt(t, 2, nil, nil).Header)
	if !ok || rid != "h" || !repair {
		t.Fatalf("repaired fallback: %q %v %v", rid, repair, ok)
	}
	// The extension rebinds the SSRC.
	rid, _, _ = r.Resolve(&pkt(t, 1, map[uint8]string{ridExt: "l"}, nil).Header)
	if rid != "l" {
		t.Fatalf("rebind: %q", rid)
	}
	if rid, _, _ = r.Resolve(&pkt(t, 1, nil, nil).Header); rid != "l" {
		t.Fatalf("rebind fallback: %q", rid)
	}

	r.Bind(9, "m", false)
	if rid, _, ok = r.Resolve(&pkt(t, 9, nil, nil).Header); !ok || rid != "m" {
		t.Fatalf("bind: %q %v", rid, ok)
	}
	r.Forget(9)
	if _, _, ok = r.Resolve(&pkt(t, 9, nil, nil).Header); ok {
		t.Fatal("forgotten ssrc resolved")
	}
}

func TestResolverDisabledExtensions(t *testing.T) {
	r := NewResolver(0, 0)
	if _, _, ok := r.Resolve(&pkt(t, 1, map[uint8]string{ridExt: "h"}, nil).Header); ok {
		t.Fatal("resolved without extension ids")
	}
}

func TestRates(t *testing.T) {
	r := NewRates(time.Second)
	t0 := time.Unix(1000, 0)
	if r.Bitrate("h", t0) != 0 {
		t.Fatal("unknown layer")
	}
	// 100 packets of 1250 bytes over one second is 1 Mbit/s.
	for i := 0; i < 100; i++ {
		r.Add("h", 1250, t0.Add(time.Duration(i)*10*time.Millisecond))
	}
	now := t0.Add(999 * time.Millisecond)
	if got := r.Bitrate("h", now); got < 950_000 || got > 1_050_000 {
		t.Fatalf("got %d", got)
	}
	if r.Bitrate("l", now) != 0 {
		t.Fatal("other layer")
	}
	// Everything ages out of the window.
	if got := r.Bitrate("h", now.Add(2*time.Second)); got != 0 {
		t.Fatalf("stale: %d", got)
	}
}

func TestRatesStartup(t *testing.T) {
	r := NewRates(time.Second)
	t0 := time.Unix(1000, 0)
	// 12500 bytes in the first 100ms bucket extrapolates to 1 Mbit/s, not 100 kbit/s.
	r.Add("h", 12500, t0)
	if got := r.Bitrate("h", t0.Add(50*time.Millisecond)); got != 1_000_000 {
		t.Fatalf("got %d", got)
	}
}
