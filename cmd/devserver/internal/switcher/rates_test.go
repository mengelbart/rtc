package switcher

import (
	"testing"
	"time"
)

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
