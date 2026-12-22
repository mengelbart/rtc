package main

import (
	"errors"
	"fmt"
	"slices"

	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/transport"
)

// Payload types and header extension ids of the subscriber offers.
const (
	outAudioPT     = 111
	outVideoPT     = 96
	outRTXPT       = 97
	outTransportCC = 2
	outVideoClock  = 90000
	outAudioClock  = 48000
	outCNAME       = "rtc"
)

// outCodecs are the codecs the server offers on the subscriber transport.
var outCodecs = map[jsep.Kind][]jsep.Codec{
	jsep.KindAudio: {
		{PayloadType: outAudioPT, Name: "opus", ClockRate: outAudioClock, Channels: 2, Fmtp: "minptime=10;useinbandfec=1", Feedback: []string{jsep.FeedbackTransportCC}},
	},
	jsep.KindVideo: {
		{PayloadType: outVideoPT, Name: "VP8", ClockRate: outVideoClock, Feedback: []string{jsep.FeedbackTransportCC, jsep.FeedbackNACK, jsep.FeedbackPLI, jsep.FeedbackFIR}},
		{PayloadType: outRTXPT, Name: "rtx", ClockRate: outVideoClock, Fmtp: "apt=96"},
	},
}

// sendable reports whether the publisher codec is the one the subscriber offer carries, since
// payloads are forwarded without transcoding.
func sendable(m *offerMedia) bool {
	switch m.Kind {
	case jsep.KindAudio:
		return m.Codec.Name == "opus"
	case jsep.KindVideo:
		return m.Codec.Name == "VP8"
	}
	return false
}

// subscribeOffer returns the server's offer with one section per entry, sendonly while the entry
// has a track and inactive once it was removed.
func subscribeOffer(sections []*section, p transport.Parameters) jsep.Local {
	l := jsep.Local{Transport: p}
	for _, s := range sections {
		m := jsep.Media{
			Mid:              s.mid,
			Kind:             s.kind,
			Direction:        jsep.DirectionInactive,
			Codecs:           outCodecs[s.kind],
			Feedback:         []string{jsep.FeedbackCCFB},
			HeaderExtensions: []jsep.HeaderExtension{{ID: outTransportCC, URI: jsep.ExtTransportCC}},
		}
		if d := s.down; d != nil {
			streamID := d.track.pub.id
			trackID := fmt.Sprintf("%s-%s-%s", streamID, s.kind, d.track.mid)
			msid := streamID + " " + trackID
			m.Direction = jsep.DirectionSendOnly
			m.MSID = []string{streamID, trackID}
			m.SSRCs = []jsep.SSRC{{SSRC: d.ssrc, CNAME: outCNAME, MSID: msid}}
			if s.kind == jsep.KindVideo {
				m.SSRCs = append(m.SSRCs, jsep.SSRC{SSRC: d.rtxSSRC, CNAME: outCNAME, MSID: msid})
				m.SSRCGroups = []jsep.SSRCGroup{{Semantics: "FID", SSRCs: []uint32{d.ssrc, d.rtxSSRC}}}
			}
		}
		l.Media = append(l.Media, m)
	}
	return l
}

// subscribeAnswer is what the server needs from the answer to a subscriber offer.
type subscribeAnswer struct {
	remote transport.Parameters
	role   transport.DTLSRole
	// transportCC is set if the client accepted the transport-wide sequence number extension.
	transportCC bool
	// ccfb is set if the client accepted CCFB for all media it receives.
	ccfb bool
	// videoWithoutRTX is set if the client receives video on a section without RTX.
	videoWithoutRTX bool
	// receiving and rtx are indexed like the m-sections.
	receiving, rtx []bool
}

// useCCFB reports whether the server should rely on CCFB. Without RTX, a retransmission has the
// SSRC and sequence number of the original, which CCFB cannot tell apart, so transport-cc is preferred.
func (a subscribeAnswer) useCCFB() bool {
	return a.ccfb && (!a.videoWithoutRTX || !a.transportCC)
}

// mediaCodec returns the codec of s that carries media, as offered in outCodecs.
func mediaCodec(s *jsep.Section) jsep.Codec {
	pt := uint8(outAudioPT)
	if s.Kind == jsep.KindVideo {
		pt = outVideoPT
	}
	c, _ := s.Codec(pt)
	return c
}

// parseSubscribeAnswer checks the client's answer to the subscriber offer.
func parseSubscribeAnswer(raw string, offer jsep.Local) (subscribeAnswer, error) {
	var a subscribeAnswer
	d, err := jsep.Parse(raw)
	if err != nil {
		return a, fmt.Errorf("parse subscribe answer: %w", err)
	}
	if err := jsep.DefaultRules.Check(d); err != nil {
		return a, fmt.Errorf("subscribe answer: %w", err)
	}
	if a.role, err = jsep.CheckAnswer(offer, d); err != nil {
		return a, fmt.Errorf("subscribe answer: %w", err)
	}
	ccfb := true
	for _, s := range d.Sections {
		receiving := !s.Rejected && s.Direction != jsep.DirectionInactive
		a.receiving = append(a.receiving, receiving)
		_, rtx := s.Codec(outRTXPT)
		a.rtx = append(a.rtx, rtx)
		if receiving && s.Kind == jsep.KindVideo && !rtx {
			a.videoWithoutRTX = true
		}
		if _, ok := s.HeaderExtensionID(jsep.ExtTransportCC); ok && receiving {
			a.transportCC = true
		}
		if receiving && !slices.Contains(mediaCodec(s).Feedback, jsep.FeedbackCCFB) {
			ccfb = false
		}
	}
	a.ccfb = ccfb && slices.Contains(a.receiving, true)
	a.remote = d.Transport()
	if len(a.remote.Fingerprints) == 0 {
		return a, errors.New("subscribe answer has no media")
	}
	return a, nil
}
