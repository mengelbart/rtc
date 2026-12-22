package jsep

import (
	"slices"
	"strings"
)

// Header extension URIs.
const (
	ExtMid         = "urn:ietf:params:rtp-hdrext:sdes:mid"
	ExtRID         = "urn:ietf:params:rtp-hdrext:sdes:rtp-stream-id"
	ExtRepairedRID = "urn:ietf:params:rtp-hdrext:sdes:repaired-rtp-stream-id"
	ExtAbsSendTime = "http://www.webrtc.org/experiments/rtp-hdrext/abs-send-time"
	ExtTransportCC = "http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01"
)

// RTCP feedback values of a=rtcp-fb.
const (
	FeedbackNACK        = "nack"
	FeedbackPLI         = "nack pli"
	FeedbackFIR         = "ccm fir"
	FeedbackTransportCC = "transport-cc"
	// FeedbackCCFB is the congestion control feedback of RFC 8888. It applies
	// to all payload types, so it belongs into Media.Feedback.
	FeedbackCCFB = "ack ccfb"
)

// DefaultCodecs returns the codecs offered by default for kind: Opus for
// audio, VP8 and H.264 with RTX for video, with NACK, PLI and transport-cc
// feedback. It returns a new slice on every call.
func DefaultCodecs(kind Kind) []Codec {
	videoFB := []string{FeedbackTransportCC, FeedbackNACK, FeedbackPLI}
	switch kind {
	case KindAudio:
		return []Codec{
			{PayloadType: 111, Name: "opus", ClockRate: 48000, Channels: 2, Fmtp: "minptime=10;useinbandfec=1", Feedback: []string{FeedbackTransportCC}},
		}
	case KindVideo:
		return []Codec{
			{PayloadType: 96, Name: "VP8", ClockRate: 90000, Feedback: slices.Clone(videoFB)},
			{PayloadType: 97, Name: "rtx", ClockRate: 90000, Fmtp: "apt=96"},
			{PayloadType: 102, Name: "H264", ClockRate: 90000, Fmtp: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", Feedback: slices.Clone(videoFB)},
			{PayloadType: 103, Name: "rtx", ClockRate: 90000, Fmtp: "apt=102"},
		}
	}
	return nil
}

// DefaultHeaderExtensions returns the header extensions offered by default
// for kind, with ids that are unique across kinds so that all sections can
// share one BUNDLE group. It returns a new slice on every call.
func DefaultHeaderExtensions(kind Kind) []HeaderExtension {
	switch kind {
	case KindAudio:
		return []HeaderExtension{{ID: 1, URI: ExtMid}, {ID: 2, URI: ExtTransportCC}}
	case KindVideo:
		return []HeaderExtension{{ID: 1, URI: ExtMid}, {ID: 2, URI: ExtTransportCC}, {ID: 3, URI: ExtRID}, {ID: 4, URI: ExtRepairedRID}}
	}
	return nil
}

// MatchCodecs returns the offered codecs that match a supported one, in
// offered order with the offered payload types and fmtp. Codecs match by name,
// clock rate and channels, H.264 also by profile and packetization mode.
// Feedback is reduced to the values both list. An rtx codec is kept if
// supported lists rtx and its associated payload type is kept.
func MatchCodecs(offered, supported []Codec) []Codec {
	var out []Codec
	kept := make(map[uint8]bool)
	for _, o := range offered {
		if isRTX(o) {
			continue
		}
		i := slices.IndexFunc(supported, func(s Codec) bool { return sameCodec(o, s) && sameH264Mode(o, s) })
		if i < 0 {
			continue
		}
		c := o
		c.Feedback = nil
		for _, fb := range o.Feedback {
			if slices.Contains(supported[i].Feedback, fb) {
				c.Feedback = append(c.Feedback, fb)
			}
		}
		out = append(out, c)
		kept[o.PayloadType] = true
	}
	if !slices.ContainsFunc(supported, isRTX) {
		return out
	}
	for _, o := range offered {
		if apt, ok := APT(o); ok && kept[apt] {
			o.Feedback = nil
			out = append(out, o)
		}
	}
	return out
}

func isRTX(c Codec) bool { return strings.EqualFold(c.Name, "rtx") }

// sameH264Mode compares profile_idc, profile_iop and packetization-mode of
// H.264 codecs, and reports true for other codecs.
func sameH264Mode(a, b Codec) bool {
	if !strings.EqualFold(a.Name, "H264") {
		return true
	}
	param := func(c Codec, key, def string) string {
		if v, ok := fmtpParam(c.Fmtp, key); ok {
			return strings.ToLower(v)
		}
		return def
	}
	profile := func(c Codec) string {
		p := param(c, "profile-level-id", "42001f")
		return p[:min(4, len(p))]
	}
	return profile(a) == profile(b) && param(a, "packetization-mode", "0") == param(b, "packetization-mode", "0")
}

// MatchHeaderExtensions returns the offered header extensions whose URI is in
// supported, with the offered ids and the direction an answer uses.
func MatchHeaderExtensions(offered, supported []HeaderExtension) []HeaderExtension {
	var out []HeaderExtension
	for _, o := range offered {
		if !slices.ContainsFunc(supported, func(s HeaderExtension) bool { return s.URI == o.URI }) {
			continue
		}
		switch o.Direction {
		case DirectionSendOnly:
			o.Direction = DirectionRecvOnly
		case DirectionRecvOnly:
			o.Direction = DirectionSendOnly
		}
		out = append(out, o)
	}
	return out
}
