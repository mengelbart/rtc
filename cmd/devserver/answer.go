package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"

	"github.com/mengelbart/webrtc-go/internal/ice"
	"github.com/pion/sdp/v3"
)

const midExtURI = "urn:ietf:params:rtp-hdrext:sdes:mid"

// preferredCodecs lists the codec names the spike accepts per media kind, in order of preference.
var preferredCodecs = map[string][]string{
	"audio": {"opus"},
	"video": {"VP8", "H264", "VP9", "AV1"},
}

// offer holds the parts of a publish offer the spike answer needs.
type offer struct {
	ICE         ice.Credentials
	Fingerprint string
	Setup       string
	Media       []offerMedia
}

type offerMedia struct {
	Kind      string
	Proto     string
	Mid       string
	Direction string
	// Codec is nil when no preferred codec is offered.
	Codec    *codec
	MidExtID int
}

type codec struct {
	PT     string
	Rtpmap string
	Fmtp   string
}

func parseOffer(raw string) (*offer, error) {
	var s sdp.SessionDescription
	if err := s.UnmarshalString(raw); err != nil {
		return nil, fmt.Errorf("parse offer: %w", err)
	}
	o := &offer{}
	o.ICE.Ufrag, _ = s.Attribute("ice-ufrag")
	o.ICE.Pwd, _ = s.Attribute("ice-pwd")
	o.Fingerprint, _ = s.Attribute("fingerprint")
	o.Setup, _ = s.Attribute("setup")

	for _, md := range s.MediaDescriptions {
		m := offerMedia{
			Kind:      md.MediaName.Media,
			Proto:     strings.Join(md.MediaName.Protos, "/"),
			Direction: "sendrecv",
		}
		rtpmaps := map[string]string{}
		fmtps := map[string]string{}
		for _, a := range md.Attributes {
			switch a.Key {
			case "mid":
				m.Mid = a.Value
			case "ice-ufrag":
				o.ICE.Ufrag = a.Value
			case "ice-pwd":
				o.ICE.Pwd = a.Value
			case "fingerprint":
				o.Fingerprint = a.Value
			case "setup":
				o.Setup = a.Value
			case "sendrecv", "sendonly", "recvonly", "inactive":
				m.Direction = a.Key
			case "rtpmap", "fmtp":
				pt, rest, ok := strings.Cut(a.Value, " ")
				if !ok {
					continue
				}
				if a.Key == "rtpmap" {
					rtpmaps[pt] = rest
				} else {
					fmtps[pt] = rest
				}
			case "extmap":
				id, uri, ok := strings.Cut(a.Value, " ")
				if ok && uri == midExtURI {
					m.MidExtID, _ = strconv.Atoi(id)
				}
			}
		}
		m.Codec = pickCodec(m.Kind, md.MediaName.Formats, rtpmaps, fmtps)
		o.Media = append(o.Media, m)
	}
	if o.ICE.Ufrag == "" || o.ICE.Pwd == "" {
		return nil, errors.New("offer has no ICE credentials")
	}
	if o.Fingerprint == "" {
		return nil, errors.New("offer has no fingerprint")
	}
	if o.Setup != "actpass" && o.Setup != "active" {
		return nil, fmt.Errorf("offer has a=setup:%s, the server only supports passive", o.Setup)
	}
	if len(o.Media) == 0 {
		return nil, errors.New("offer has no media")
	}
	return o, nil
}

func pickCodec(kind string, formats []string, rtpmaps, fmtps map[string]string) *codec {
	for _, name := range preferredCodecs[kind] {
		for _, pt := range formats {
			encoding, _, _ := strings.Cut(rtpmaps[pt], "/")
			if strings.EqualFold(encoding, name) {
				return &codec{PT: pt, Rtpmap: rtpmaps[pt], Fmtp: fmtps[pt]}
			}
		}
	}
	return nil
}

func (m offerMedia) accepted() bool {
	return m.Codec != nil && m.Mid != "" && strings.HasSuffix(m.Proto, "SAVPF")
}

// answerDirection returns the receive-side direction for an offered direction.
func answerDirection(offered string) string {
	if offered == "sendonly" || offered == "sendrecv" {
		return "recvonly"
	}
	return "inactive"
}

// answerParams are the server-side values of an answer.
type answerParams struct {
	ICE         ice.Credentials
	Candidates  []string
	Fingerprint string
}

// buildAnswer writes a minimal ICE-lite, DTLS passive answer that receives one codec per accepted m-line.
func buildAnswer(o *offer, p answerParams) (string, error) {
	var bundle []string
	for _, m := range o.Media {
		if m.accepted() {
			bundle = append(bundle, m.Mid)
		}
	}
	if len(bundle) == 0 {
		return "", errors.New("offer has no acceptable media")
	}

	var b strings.Builder
	line := func(format string, args ...any) {
		fmt.Fprintf(&b, format, args...)
		b.WriteString("\r\n")
	}
	line("v=0")
	line("o=- %d 2 IN IP4 0.0.0.0", rand.Uint64()>>1)
	line("s=-")
	line("t=0 0")
	line("a=group:BUNDLE %s", strings.Join(bundle, " "))
	line("a=ice-lite")
	for _, m := range o.Media {
		if !m.accepted() {
			format := "0"
			if m.Proto == "UDP/DTLS/SCTP" {
				format = "webrtc-datachannel"
			}
			line("m=%s 0 %s %s", m.Kind, m.Proto, format)
			line("c=IN IP4 0.0.0.0")
			if m.Mid != "" {
				line("a=mid:%s", m.Mid)
			}
			line("a=inactive")
			continue
		}
		line("m=%s 9 %s %s", m.Kind, m.Proto, m.Codec.PT)
		line("c=IN IP4 0.0.0.0")
		line("a=mid:%s", m.Mid)
		line("a=ice-ufrag:%s", p.ICE.Ufrag)
		line("a=ice-pwd:%s", p.ICE.Pwd)
		line("a=fingerprint:%s", p.Fingerprint)
		line("a=setup:passive")
		line("a=rtcp-mux")
		line("a=%s", answerDirection(m.Direction))
		if m.MidExtID > 0 {
			line("a=extmap:%d %s", m.MidExtID, midExtURI)
		}
		line("a=rtpmap:%s %s", m.Codec.PT, m.Codec.Rtpmap)
		if m.Codec.Fmtp != "" {
			line("a=fmtp:%s %s", m.Codec.PT, m.Codec.Fmtp)
		}
		if m.Mid == bundle[0] {
			for _, c := range p.Candidates {
				line("a=candidate:%s", c)
			}
			line("a=end-of-candidates")
		}
	}
	return b.String(), nil
}
