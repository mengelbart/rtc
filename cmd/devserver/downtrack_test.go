package main

import (
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/mengelbart/rtc/cmd/devserver/internal/switcher"
	"github.com/mengelbart/rtc/jsep"
	"github.com/pion/rtp"
)

func TestDownTrackFallsBackWhenLayerStops(t *testing.T) {
	rates := switcher.NewRates(rateWindow)
	d := newDownTrack(slog.New(slog.DiscardHandler), &track{
		kind: jsep.KindVideo, rids: []string{"q", "h", "f"}, rates: rates,
	}, nil)
	keyframe := &rtp.Packet{Header: rtp.Header{SSRC: 3}, Payload: []byte{0x10, 0x00}}
	d.switcher.SetTarget("f")
	if !d.switcher.Process("f", keyframe).Switched {
		t.Fatal("expected to start on f")
	}

	now := time.Unix(1000, 0)
	rates.Add("f", 1000, now.Add(-layerIdle))
	rates.Add("h", 500, now.Add(-layerIdle))
	d.allocate(math.MaxUint64, now)
	if got := d.switcher.Target(); got != "f" {
		t.Fatalf("target with no active lower layer = %q, want f", got)
	}

	rates.Add("q", 250, now)
	d.allocate(math.MaxUint64, now)
	if rates.Bitrate("f", now) == 0 {
		t.Fatal("test requires f to remain in the rate window")
	}
	if got := d.switcher.Target(); got != "q" {
		t.Fatalf("target after f stopped = %q, want q", got)
	}
	if got, _ := d.switcher.Current(); got != "f" {
		t.Fatalf("current layer before the fallback keyframe = %q, want f", got)
	}

	keyframe.SSRC = 1
	if !d.switcher.Process("q", keyframe).Switched {
		t.Fatal("expected to switch on the q keyframe")
	}
}
