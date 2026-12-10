package demux

import (
	"bytes"
	"testing"
	"time"

	"github.com/pion/transport/v5/dpipe"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		b    []byte
		want Kind
	}{
		{nil, KindUnknown},
		{[]byte{0x00, 0x01}, KindSTUN},
		{[]byte{0x01, 0x01}, KindSTUN},
		{[]byte{16}, KindZRTP},
		{[]byte{20, 0xfe}, KindDTLS},
		{[]byte{22, 0xfe}, KindDTLS},
		{[]byte{63}, KindDTLS},
		{[]byte{64}, KindTURN},
		{[]byte{79}, KindTURN},
		{[]byte{80}, KindUnknown},
		{[]byte{0x80}, KindUnknown},
		{[]byte{0x80, 96}, KindRTP},
		{[]byte{0x80, 0x80 | 96}, KindRTP},
		{[]byte{0x80, 111}, KindRTP},
		{[]byte{0x80, 200}, KindRTCP},
		{[]byte{0x81, 205}, KindRTCP},
		{[]byte{0x8f, 206}, KindRTCP},
		{[]byte{0x80, 192}, KindRTCP},
		{[]byte{0x80, 223}, KindRTCP},
		{[]byte{0x80, 224}, KindRTP},
		{[]byte{0xbf, 96}, KindRTP},
		{[]byte{0xc0, 96}, KindUnknown},
	} {
		if got := Classify(tc.b); got != tc.want {
			t.Errorf("Classify(%v) = %v, want %v", tc.b, got, tc.want)
		}
	}
}

func TestDemux(t *testing.T) {
	a, b := dpipe.Pipe()
	d := New(a, KindDTLS, KindRTP, KindRTCP)
	defer d.Close()

	packets := map[Kind][]byte{
		KindDTLS: {22, 0xfe, 0xfd, 1},
		KindRTP:  {0x80, 96, 0, 1},
		KindRTCP: {0x80, 200, 0, 1},
	}
	if _, err := b.Write([]byte{0x00, 0x01, 0, 0}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []Kind{KindDTLS, KindRTP, KindRTCP} {
		if _, err := b.Write(packets[k]); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, 64)
	for k, want := range packets {
		e := d.Endpoint(k)
		_ = e.SetReadDeadline(time.Now().Add(time.Second))
		n, err := e.Read(buf)
		if err != nil {
			t.Fatalf("%v: %v", k, err)
		}
		if !bytes.Equal(buf[:n], want) {
			t.Fatalf("%v: got %v, want %v", k, buf[:n], want)
		}
	}
	if d.Endpoint(KindSTUN) != nil {
		t.Fatal("unexpected STUN endpoint")
	}

	if _, err := d.Endpoint(KindRTP).Write([]byte("out")); err != nil {
		t.Fatal(err)
	}
	_ = b.SetReadDeadline(time.Now().Add(time.Second))
	n, err := b.Read(buf)
	if err != nil || string(buf[:n]) != "out" {
		t.Fatalf("write: %q %v", buf[:n], err)
	}

	_ = d.Endpoint(KindDTLS).Close()
	if _, err := b.Write(packets[KindDTLS]); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(packets[KindRTP]); err != nil {
		t.Fatal(err)
	}
	e := d.Endpoint(KindRTP)
	_ = e.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := e.Read(buf); err != nil {
		t.Fatalf("RTP after DTLS endpoint close: %v", err)
	}

	_ = d.Close()
	select {
	case <-d.Done():
	case <-time.After(time.Second):
		t.Fatal("read loop did not stop")
	}
}

func TestDemuxHandler(t *testing.T) {
	a, b := dpipe.Pipe()
	type pkt struct {
		kind Kind
		data []byte
		at   time.Time
	}
	got := make(chan pkt, 4)
	before := time.Now()
	d := NewHandler(a, func(k Kind, data []byte, at time.Time) {
		got <- pkt{k, append([]byte(nil), data...), at}
	}, KindDTLS)
	defer d.Close()
	defer b.Close()

	for _, p := range [][]byte{{22, 1}, {0x80, 96, 1}, {0x80, 200, 2}} {
		if _, err := b.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []pkt{{kind: KindRTP, data: []byte{0x80, 96, 1}}, {kind: KindRTCP, data: []byte{0x80, 200, 2}}} {
		select {
		case p := <-got:
			if p.kind != want.kind || !bytes.Equal(p.data, want.data) || p.at.Before(before) {
				t.Fatalf("got %v %x at %v", p.kind, p.data, p.at)
			}
		case <-time.After(time.Second):
			t.Fatal("timeout")
		}
	}
	buf := make([]byte, 16)
	if n, err := d.Endpoint(KindDTLS).Read(buf); err != nil || !bytes.Equal(buf[:n], []byte{22, 1}) {
		t.Fatalf("DTLS endpoint got %x %v", buf[:n], err)
	}
}
