package transport_test

import (
	"context"
	"testing"

	"github.com/mengelbart/webrtc-go/internal/testpeer"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// TestSendTrackExample runs the wiring of Example_sendTrack against a test peer.
func TestSendTrackExample(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	peer := testpeer.New(t)
	t.Cleanup(peer.Close)

	var offer *jsep.Description
	answerOffer := func(raw string) (string, error) {
		var err error
		if offer, err = jsep.Parse(raw); err != nil {
			return "", err
		}
		o := offer.Sections[0]
		return jsep.Answer(offer, jsep.Local{
			Transport: peer.Parameters(),
			Media: []jsep.Media{{
				Mid:              o.Mid,
				Kind:             o.Kind,
				Direction:        jsep.DirectionRecvOnly,
				Codecs:           jsep.MatchCodecs(o.Codecs, jsep.DefaultCodecs(o.Kind)),
				HeaderExtensions: jsep.MatchHeaderExtensions(o.HeaderExtensions, jsep.DefaultHeaderExtensions(o.Kind)),
			}},
		})
	}
	keyframes := make(chan struct{}, 1)
	cfg := transport.Config{Mux: newMux(t), IncludeLoopback: true}
	s, err := sendTrack(ctx, cfg, answerOffer, func() {
		select {
		case keyframes <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Conn.Close() })
	if err := peer.ConnectServer(ctx, offer.Transport()); err != nil {
		t.Fatal(err)
	}

	pkt := &rtp.Packet{Version: 2, PayloadType: sendVP8PT, SequenceNumber: 1, SSRC: sendVideoSSRC, Payload: []byte("frame")}
	if err := s.Pacer.Enqueue(pkt); err != nil {
		t.Fatal(err)
	}
	var got rtp.Packet
	if err := got.Unmarshal(recv(t, peer.RTP)); err != nil {
		t.Fatal(err)
	}
	if got.SSRC != sendVideoSSRC || string(got.Payload) != "frame" {
		t.Fatalf("got SSRC %#x payload %q", got.SSRC, got.Payload)
	}
	if got.GetExtension(sendTransportCCID) == nil {
		t.Fatal("packet has no transport-cc sequence number")
	}

	pli, err := rtcp.Marshal([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: sendVideoSSRC}})
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteRTCP(pli); err != nil {
		t.Fatal(err)
	}
	recv(t, keyframes)
}
