package main

import (
	"errors"
	"fmt"
	"math/rand/v2"

	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/transport"
)

// outCodecs are the codecs the server offers for a track on the subscriber transport.
var outCodecs = map[jsep.Kind]jsep.Codec{
	jsep.KindAudio: {PayloadType: 111, Name: "opus", ClockRate: 48000, Channels: 2, Fmtp: "minptime=10;useinbandfec=1"},
	jsep.KindVideo: {PayloadType: 96, Name: "VP8", ClockRate: 90000, Feedback: []string{jsep.FeedbackPLI}},
}

// echoStreamID is the msid stream id of all subscriber tracks.
const echoStreamID = "echo"

// newTrack returns the echo track for an accepted publisher section, or nil if the codec cannot be echoed.
func newTrack(m *offerMedia) *track {
	out, ok := outCodecs[m.Kind]
	if !ok || !echoable(m) {
		return nil
	}
	t := &track{
		kind:    m.Kind,
		mid:     m.Mid,
		pubPT:   m.Codec.PayloadType,
		outPT:   out.PayloadType,
		outSSRC: rand.Uint32() | 1,
		codec:   out,
	}
	if m.Simulcast != nil && len(m.Simulcast.Send) > 0 {
		t.forwardRID = m.Simulcast.Send[0][0].RID
	}
	return t
}

// echoable reports whether the publisher codec is the one the subscriber offer carries, since
// payloads are forwarded without transcoding.
func echoable(m *offerMedia) bool {
	switch m.Kind {
	case jsep.KindAudio:
		return m.Codec.Name == "opus"
	case jsep.KindVideo:
		return m.Codec.Name == "VP8"
	}
	return false
}

// subscribeOffer returns the server's sendonly offer with one section per track.
func subscribeOffer(tracks []*track, p transport.Parameters) jsep.Local {
	l := jsep.Local{Transport: p}
	for _, t := range tracks {
		trackID := fmt.Sprintf("%s-%s", t.kind, t.mid)
		msid := echoStreamID + " " + trackID
		l.Media = append(l.Media, jsep.Media{
			Mid:       t.mid,
			Kind:      t.kind,
			Direction: jsep.DirectionSendOnly,
			MSID:      []string{echoStreamID, trackID},
			Codecs:    []jsep.Codec{t.codec},
			SSRCs:     []jsep.SSRC{{SSRC: t.outSSRC, CNAME: "webrtc-go", MSID: msid}},
		})
	}
	return l
}

// parseSubscribeAnswer checks the browser's answer to the subscriber offer and returns its ICE
// credentials and DTLS fingerprints, and the server's DTLS role.
func parseSubscribeAnswer(raw string, offer jsep.Local) (transport.Parameters, transport.DTLSRole, error) {
	d, err := jsep.Parse(raw)
	if err != nil {
		return transport.Parameters{}, 0, fmt.Errorf("parse subscribe answer: %w", err)
	}
	if err := jsep.DefaultRules.Check(d); err != nil {
		return transport.Parameters{}, 0, fmt.Errorf("subscribe answer: %w", err)
	}
	role, err := jsep.CheckAnswer(offer, d)
	if err != nil {
		return transport.Parameters{}, 0, fmt.Errorf("subscribe answer: %w", err)
	}
	for _, s := range d.Sections {
		if s.Rejected {
			return transport.Parameters{}, 0, fmt.Errorf("subscribe answer rejects mid %q", s.Mid)
		}
	}
	remote := d.Transport()
	if len(remote.Fingerprints) == 0 {
		return remote, 0, errors.New("subscribe answer has no media")
	}
	return remote, role, nil
}
