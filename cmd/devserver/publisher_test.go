package main

import (
	"log/slog"
	"testing"
	"time"

	"github.com/mengelbart/rtc/media/feedback"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtp"
)

func TestFeedbackFitsDatagram(t *testing.T) {
	o, err := parseOffer(withCCFB(chromeLikeOffer, 2))
	if err != nil {
		t.Fatal(err)
	}
	p := newPublisher("a", slog.New(slog.DiscardHandler), o)
	now := time.Now()
	for _, seq := range []uint16{1, 1001} {
		b, err := (&rtp.Packet{Header: rtp.Header{Version: 2, SSRC: 5, SequenceNumber: seq}, Payload: []byte{1}}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		p.recordFeedback(transport.Packet{Data: b, Received: now})
	}
	out := p.dueRTCP(now.Add(feedback.DefaultInterval))
	if len(out) != 2 {
		t.Fatalf("%d datagrams, want 2", len(out))
	}
	for _, b := range out {
		if len(b) > feedback.DefaultMaxSize {
			t.Errorf("datagram of %d bytes", len(b))
		}
	}
}
