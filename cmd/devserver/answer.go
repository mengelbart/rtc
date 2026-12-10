package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/mengelbart/webrtc-go/internal/sdpmodel"
	"github.com/mengelbart/webrtc-go/transport"
)

// Header extension URIs the spike negotiates.
const (
	midExtURI         = "urn:ietf:params:rtp-hdrext:sdes:mid"
	ridExtURI         = "urn:ietf:params:rtp-hdrext:sdes:rtp-stream-id"
	repairedRIDExtURI = "urn:ietf:params:rtp-hdrext:sdes:repaired-rtp-stream-id"
)

// preferredCodecs lists the codec names the spike accepts per media kind, in order of preference.
var preferredCodecs = map[sdpmodel.Kind][]string{
	sdpmodel.KindAudio: {"opus"},
	sdpmodel.KindVideo: {"VP8", "H264", "VP9", "AV1"},
}

// offer holds the parts of a publish offer the spike answer needs.
type offer struct {
	// Remote holds the ICE credentials and fingerprints of the first active section.
	Remote transport.Parameters
	Media  []*offerMedia
}

type offerMedia struct {
	*sdpmodel.Media
	// Codec is nil when no preferred codec is offered.
	Codec *sdpmodel.Codec
	// Extension ids offered for mid, rid and repaired rid, zero when absent.
	MidExtID, RIDExtID, RepairedRIDExtID int
}

// parseOffer parses and validates a browser offer.
func parseOffer(raw string) (*offer, error) {
	d, err := sdpmodel.Parse([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("parse offer: %w", err)
	}
	if err := d.Validate(); err != nil {
		return nil, fmt.Errorf("offer: %w", err)
	}
	o := &offer{}
	for _, m := range d.Media {
		om := &offerMedia{Media: m}
		om.MidExtID, _ = m.HeaderExtensionID(midExtURI)
		om.RIDExtID, _ = m.HeaderExtensionID(ridExtURI)
		om.RepairedRIDExtID, _ = m.HeaderExtensionID(repairedRIDExtURI)
		om.Codec = pickCodec(m)
		o.Media = append(o.Media, om)
		if m.Rejected() || len(o.Remote.Fingerprints) > 0 {
			continue
		}
		o.Remote = remoteParameters(m)
	}
	if len(o.Remote.Fingerprints) == 0 {
		return nil, errors.New("offer has no active media")
	}
	return o, nil
}

// remoteParameters returns the ICE credentials and fingerprints of m.
func remoteParameters(m *sdpmodel.Media) transport.Parameters {
	p := transport.Parameters{ICEUfrag: m.ICE.Ufrag, ICEPassword: m.ICE.Pwd}
	for _, fp := range m.Fingerprints {
		p.Fingerprints = append(p.Fingerprints, transport.Fingerprint{Algorithm: fp.Algorithm, Value: fp.Value})
	}
	return p
}

func pickCodec(m *sdpmodel.Media) *sdpmodel.Codec {
	for _, name := range preferredCodecs[m.Kind] {
		for i := range m.Codecs {
			if strings.EqualFold(m.Codecs[i].Name, name) {
				return &m.Codecs[i]
			}
		}
	}
	return nil
}

func (m *offerMedia) accepted() bool {
	return m.Codec != nil && !m.Rejected() && m.Mid != ""
}

// answerDirection returns the receive-side direction for an offered direction.
func answerDirection(offered sdpmodel.Direction) sdpmodel.Direction {
	if offered == sdpmodel.DirectionSendOnly || offered == sdpmodel.DirectionSendRecv {
		return sdpmodel.DirectionRecvOnly
	}
	return sdpmodel.DirectionInactive
}

// sdpWriter writes CRLF-terminated lines.
type sdpWriter struct{ strings.Builder }

func (w *sdpWriter) line(format string, args ...any) {
	fmt.Fprintf(w, format, args...)
	w.WriteString("\r\n")
}

func (w *sdpWriter) header(bundle []string) {
	w.line("v=0")
	w.line("o=- %d 2 IN IP4 0.0.0.0", rand.Uint64()>>1)
	w.line("s=-")
	w.line("t=0 0")
	w.line("a=group:BUNDLE %s", strings.Join(bundle, " "))
	w.line("a=ice-lite")
}

func (w *sdpWriter) transport(p transport.Parameters, setup string, candidates bool) {
	w.line("a=ice-ufrag:%s", p.ICEUfrag)
	w.line("a=ice-pwd:%s", p.ICEPassword)
	for _, fp := range p.Fingerprints {
		w.line("a=fingerprint:%s", fp)
	}
	w.line("a=setup:%s", setup)
	w.line("a=rtcp-mux")
	if candidates {
		for _, c := range p.Candidates {
			w.line("a=candidate:%s", c)
		}
		w.line("a=end-of-candidates")
	}
}

// buildAnswer writes an ICE-lite, DTLS passive answer that receives one codec per accepted m-section.
func buildAnswer(o *offer, p transport.Parameters) (string, error) {
	var bundle []string
	for _, m := range o.Media {
		if m.accepted() {
			bundle = append(bundle, m.Mid)
		}
	}
	if len(bundle) == 0 {
		return "", errors.New("offer has no acceptable media")
	}

	var w sdpWriter
	w.header(bundle)
	for _, m := range o.Media {
		if !m.accepted() {
			format := "0"
			if m.Protocol == "UDP/DTLS/SCTP" {
				format = "webrtc-datachannel"
			}
			w.line("m=%s 0 %s %s", m.Kind, m.Protocol, format)
			w.line("c=IN IP4 0.0.0.0")
			if m.Mid != "" {
				w.line("a=mid:%s", m.Mid)
			}
			w.line("a=inactive")
			continue
		}
		c := m.Codec
		w.line("m=%s 9 %s %d", m.Kind, m.Protocol, c.PayloadType)
		w.line("c=IN IP4 0.0.0.0")
		w.line("a=mid:%s", m.Mid)
		w.transport(p, "passive", m.Mid == bundle[0])
		w.line("a=%s", answerDirection(m.Direction))
		for _, e := range m.HeaderExtensions {
			switch e.URI {
			case midExtURI, ridExtURI, repairedRIDExtURI:
				w.line("a=extmap:%d %s", e.ID, e.URI)
			}
		}
		w.line("a=rtpmap:%d %s", c.PayloadType, rtpmapValue(c))
		if c.Fmtp != "" {
			w.line("a=fmtp:%d %s", c.PayloadType, c.Fmtp)
		}
		if slices.Contains(c.Feedback, "nack pli") {
			w.line("a=rtcp-fb:%d nack pli", c.PayloadType)
		}
		writeRecvSimulcast(&w, m.Media)
	}
	return w.String(), nil
}

// writeRecvSimulcast mirrors the offered send-side simulcast as receive-side rids.
func writeRecvSimulcast(w *sdpWriter, m *sdpmodel.Media) {
	if m.Simulcast == nil || len(m.Simulcast.Send) == 0 {
		return
	}
	var streams []string
	for _, alts := range m.Simulcast.Send {
		var ids []string
		for _, s := range alts {
			w.line("a=rid:%s recv", s.RID)
			id := s.RID
			if s.Paused {
				id = "~" + id
			}
			ids = append(ids, id)
		}
		streams = append(streams, strings.Join(ids, ","))
	}
	w.line("a=simulcast:recv %s", strings.Join(streams, ";"))
}

func rtpmapValue(c *sdpmodel.Codec) string {
	s := fmt.Sprintf("%s/%d", c.Name, c.ClockRate)
	if c.Channels > 0 {
		s += fmt.Sprintf("/%d", c.Channels)
	}
	return s
}
