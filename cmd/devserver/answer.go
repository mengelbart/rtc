package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/transport"
)

// preferredCodecs lists the codec names the server accepts per media kind, in order of preference.
var preferredCodecs = map[jsep.Kind][]string{
	jsep.KindAudio: {"opus"},
	jsep.KindVideo: {"VP8", "H264", "VP9", "AV1"},
}

// answerExtensions are the header extensions the publish answer accepts.
var answerExtensions = []jsep.HeaderExtension{{URI: jsep.ExtMid}, {URI: jsep.ExtRID}, {URI: jsep.ExtRepairedRID}, {URI: jsep.ExtTransportCC}}

// offer holds the parts of a publish offer the answer needs.
type offer struct {
	desc *jsep.Description
	// Remote holds the ICE credentials and fingerprints of the BUNDLE transport.
	Remote transport.Parameters
	Media  []*offerMedia
}

type offerMedia struct {
	*jsep.Section
	// Codec is nil when no preferred codec is offered.
	Codec *jsep.Codec
	// RTX is the retransmission codec of Codec, nil when none is offered.
	RTX *jsep.Codec
	// Extension ids offered for mid, rid, repaired rid and transport-cc, zero when absent.
	MidExtID, RIDExtID, RepairedRIDExtID, TransportCCExtID int
}

// parseOffer parses a browser offer and checks it against the default rules.
func parseOffer(raw string) (*offer, error) {
	d, err := jsep.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse offer: %w", err)
	}
	if err := jsep.DefaultRules.Check(d); err != nil {
		return nil, fmt.Errorf("offer: %w", err)
	}
	o := &offer{desc: d, Remote: d.Transport()}
	if len(o.Remote.Fingerprints) == 0 {
		return nil, errors.New("offer has no active media")
	}
	for _, s := range d.Sections {
		om := &offerMedia{Section: s}
		om.MidExtID, _ = s.HeaderExtensionID(jsep.ExtMid)
		om.RIDExtID, _ = s.HeaderExtensionID(jsep.ExtRID)
		om.RepairedRIDExtID, _ = s.HeaderExtensionID(jsep.ExtRepairedRID)
		om.TransportCCExtID, _ = s.HeaderExtensionID(jsep.ExtTransportCC)
		om.Codec = pickCodec(s)
		om.RTX = rtxCodec(s, om.Codec)
		o.Media = append(o.Media, om)
	}
	return o, nil
}

func pickCodec(s *jsep.Section) *jsep.Codec {
	for _, name := range preferredCodecs[s.Kind] {
		for i := range s.Codecs {
			if strings.EqualFold(s.Codecs[i].Name, name) {
				return &s.Codecs[i]
			}
		}
	}
	return nil
}

// rtxCodec returns the offered retransmission codec of c, or nil.
func rtxCodec(s *jsep.Section, c *jsep.Codec) *jsep.Codec {
	if c == nil {
		return nil
	}
	for i := range s.Codecs {
		if apt, ok := jsep.APT(s.Codecs[i]); ok && apt == c.PayloadType {
			return &s.Codecs[i]
		}
	}
	return nil
}

func (m *offerMedia) accepted() bool {
	return m.Codec != nil && !m.Rejected && m.Mid != ""
}

// receiving reports whether the server receives media on the section.
func (m *offerMedia) receiving() bool {
	return m.accepted() && answerDirection(m.Direction) == jsep.DirectionRecvOnly
}

// ccfb reports whether the server sends CCFB instead of transport-cc, which it does if every
// section it receives on offers it for the selected codec.
func (o *offer) ccfb() bool {
	found := false
	for _, m := range o.Media {
		if !m.receiving() {
			continue
		}
		if !slices.Contains(m.Codec.Feedback, jsep.FeedbackCCFB) {
			return false
		}
		found = true
	}
	return found
}

// answerDirection returns the receive-side direction for an offered direction.
func answerDirection(offered jsep.Direction) jsep.Direction {
	if offered == jsep.DirectionSendOnly || offered == jsep.DirectionSendRecv {
		return jsep.DirectionRecvOnly
	}
	return jsep.DirectionInactive
}

// buildAnswer writes an ICE-lite, DTLS passive answer that receives one codec per accepted m-section,
// with NACK and RTX for video if offered. It accepts either CCFB or transport-cc.
func buildAnswer(o *offer, p transport.Parameters) (string, error) {
	l := jsep.Local{Transport: p}
	ccfb := o.ccfb()
	extensions := answerExtensions
	if ccfb {
		extensions = slices.DeleteFunc(slices.Clone(extensions), func(e jsep.HeaderExtension) bool { return e.URI == jsep.ExtTransportCC })
	}
	for _, m := range o.Media {
		if !m.accepted() {
			l.Media = append(l.Media, jsep.Media{Mid: m.Mid, Kind: m.Kind, Protocol: m.Protocol, Rejected: true})
			continue
		}
		c := *m.Codec
		c.Feedback = nil
		feedbacks := []string{jsep.FeedbackPLI}
		if !ccfb && m.TransportCCExtID != 0 {
			feedbacks = append(feedbacks, jsep.FeedbackTransportCC)
		}
		if m.Kind == jsep.KindVideo {
			feedbacks = append(feedbacks, jsep.FeedbackNACK)
		}
		for _, fb := range feedbacks {
			if slices.Contains(m.Codec.Feedback, fb) {
				c.Feedback = append(c.Feedback, fb)
			}
		}
		am := jsep.Media{
			Mid:              m.Mid,
			Kind:             m.Kind,
			Protocol:         m.Protocol,
			Direction:        answerDirection(m.Direction),
			Codecs:           []jsep.Codec{c},
			HeaderExtensions: jsep.MatchHeaderExtensions(m.HeaderExtensions, extensions),
		}
		if ccfb && slices.Contains(m.Codec.Feedback, jsep.FeedbackCCFB) {
			am.Feedback = []string{jsep.FeedbackCCFB}
		}
		if m.Kind == jsep.KindVideo && m.RTX != nil {
			rtx := *m.RTX
			rtx.Feedback = nil
			am.Codecs = append(am.Codecs, rtx)
		}
		recvSimulcast(&am, m.Section)
		l.Media = append(l.Media, am)
	}
	if !slices.ContainsFunc(l.Media, func(m jsep.Media) bool { return !m.Rejected }) {
		return "", errors.New("offer has no acceptable media")
	}
	return jsep.Answer(o.desc, l)
}

// recvSimulcast mirrors the offered send-side simulcast as receive-side rids.
func recvSimulcast(am *jsep.Media, s *jsep.Section) {
	if s.Simulcast == nil || len(s.Simulcast.Send) == 0 {
		return
	}
	for _, alts := range s.Simulcast.Send {
		for _, st := range alts {
			am.RIDs = append(am.RIDs, jsep.RID{ID: st.RID, Direction: "recv"})
		}
	}
	am.Simulcast = &jsep.Simulcast{Recv: s.Simulcast.Send}
}
