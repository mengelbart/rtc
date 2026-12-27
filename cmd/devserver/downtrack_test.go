package main

import (
	"context"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/mengelbart/rtc/cmd/devserver/internal/switcher"
	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/media/pacer"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtcp"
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
	d.allocate(math.MaxUint64, 0, now)
	if got := d.switcher.Target(); got != "f" {
		t.Fatalf("target with no active lower layer = %q, want f", got)
	}

	rates.Add("q", 250, now)
	d.allocate(math.MaxUint64, 0, now)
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

func TestDownTrackHoldsLayerBeforeSwitchingDown(t *testing.T) {
	const fits, short = 10_000_000, 100_000
	type step struct {
		after      time.Duration
		budget     uint64
		queueDelay time.Duration
		want       string
	}
	for _, tt := range []struct {
		name  string
		steps []step
	}{
		{"short dip", []step{{0, short, 0, "h"}, {downswitchHold / 2, short, 0, "h"}, {downswitchHold * 3 / 4, fits, 0, "h"}, {downswitchHold, short, 0, "h"}}},
		{"lasting drop", []step{{0, short, 0, "h"}, {downswitchHold - 1, short, 0, "h"}, {downswitchHold, short, 0, "q"}}},
		{"long queue", []step{{0, short, maxQueueDelay, "h"}, {downswitchHold / 2, short, maxQueueDelay + 1, "q"}}},
		{"long queue that fits", []step{{0, fits, 2 * maxQueueDelay, "h"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rates := switcher.NewRates(rateWindow)
			d := newDownTrack(slog.New(slog.DiscardHandler), &track{
				kind: jsep.KindVideo, rids: []string{"q", "h"}, rates: rates,
			}, nil)
			d.switcher.SetTarget("h")
			start := time.Unix(1000, 0)
			for _, s := range tt.steps {
				now := start.Add(s.after)
				rates.Add("q", 1000, now)
				rates.Add("h", 20_000, now)
				d.allocate(s.budget, s.queueDelay, now)
				if got := d.switcher.Target(); got != s.want {
					t.Fatalf("after %v: target %q, want %q", s.after, got, s.want)
				}
			}
		})
	}
}

func TestDownTrackRetransmitsOnceWhileQueued(t *testing.T) {
	for _, rtx := range []bool{false, true} {
		p := pacer.New(nil, func([]byte, transport.ECN) (time.Time, error) { return time.Now(), nil }, pacer.Options{})
		d := newDownTrack(slog.New(slog.DiscardHandler), &track{kind: jsep.KindVideo, rids: []string{""}}, nil)
		d.activate(p, rtx, false)
		now := time.Now()
		d.responder.Record(&rtp.Packet{Header: rtp.Header{SSRC: d.ssrc, SequenceNumber: 7}, Payload: []byte{1}}, now)
		nack := &rtcp.TransportLayerNack{MediaSSRC: d.ssrc, Nacks: []rtcp.NackPair{{PacketID: 7}}}

		d.retransmit(nack, now)
		first := d.pending[7]
		if first == nil || !p.Queued(first) {
			t.Fatalf("rtx=%v: retransmission not queued", rtx)
		}
		d.retransmit(nack, now.Add(rtxMinInterval))
		if d.pending[7] != first {
			t.Fatalf("rtx=%v: queued a second copy", rtx)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = p.Run(ctx)
		}()
		for p.Queued(first) {
			time.Sleep(time.Millisecond)
		}
		cancel()
		<-done

		d.retransmit(nack, now.Add(2*rtxMinInterval))
		if d.pending[7] == first || !p.Queued(d.pending[7]) {
			t.Fatalf("rtx=%v: no retransmission after the first one was sent", rtx)
		}
	}
}

func TestDownTrackIgnoresNACKWithCCFBWithoutRTX(t *testing.T) {
	p := pacer.New(nil, func([]byte, transport.ECN) (time.Time, error) { return time.Now(), nil }, pacer.Options{})
	for _, rtx := range []bool{false, true} {
		d := newDownTrack(slog.New(slog.DiscardHandler), &track{kind: jsep.KindVideo, rids: []string{""}}, nil)
		d.activate(p, rtx, true)
		if got := d.responder != nil; got != rtx {
			t.Errorf("rtx=%v: answers NACKs: %v", rtx, got)
		}
		d.retransmit(&rtcp.TransportLayerNack{MediaSSRC: d.ssrc, Nacks: []rtcp.NackPair{{PacketID: 7}}}, time.Now())
	}
}
