package streams

import (
	"testing"

	"github.com/pion/rtp"
)

const (
	midExt      = 3
	ridExt      = 4
	repairedExt = 5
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
