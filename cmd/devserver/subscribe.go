package main

import (
	"errors"
	"fmt"
	"math/rand/v2"

	"github.com/mengelbart/webrtc-go/internal/ice"
	"github.com/mengelbart/webrtc-go/internal/sdpmodel"
)

// outCodec is the codec the server offers for a track on the subscriber transport.
type outCodec struct {
	pt     uint8
	rtpmap string
	fmtp   string
	// pli is set when the codec offers a=rtcp-fb nack pli.
	pli bool
}

var outCodecs = map[sdpmodel.Kind]outCodec{
	sdpmodel.KindAudio: {pt: 111, rtpmap: "opus/48000/2", fmtp: "minptime=10;useinbandfec=1"},
	sdpmodel.KindVideo: {pt: 96, rtpmap: "VP8/90000", pli: true},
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
		outPT:   out.pt,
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
	case sdpmodel.KindAudio:
		return m.Codec.Name == "opus"
	case sdpmodel.KindVideo:
		return m.Codec.Name == "VP8"
	}
	return false
}

// buildSubscribeOffer writes the server's sendonly offer with one section per track.
func buildSubscribeOffer(tracks []*track, p answerParams) string {
	bundle := make([]string, len(tracks))
	for i, t := range tracks {
		bundle[i] = t.mid
	}
	var w sdpWriter
	w.header(bundle)
	for i, t := range tracks {
		c := t.codec
		trackID := fmt.Sprintf("%s-%s", t.kind, t.mid)
		w.line("m=%s 9 UDP/TLS/RTP/SAVPF %d", t.kind, c.pt)
		w.line("c=IN IP4 0.0.0.0")
		w.line("a=mid:%s", t.mid)
		w.transport(p, "actpass", i == 0)
		w.line("a=sendonly")
		w.line("a=msid:%s %s", echoStreamID, trackID)
		w.line("a=rtpmap:%d %s", c.pt, c.rtpmap)
		if c.fmtp != "" {
			w.line("a=fmtp:%d %s", c.pt, c.fmtp)
		}
		if c.pli {
			w.line("a=rtcp-fb:%d nack pli", c.pt)
		}
		w.line("a=ssrc:%d cname:webrtc-go", t.outSSRC)
		w.line("a=ssrc:%d msid:%s %s", t.outSSRC, echoStreamID, trackID)
	}
	return w.String()
}

// parseSubscribeAnswer checks the browser's answer to the subscriber offer and returns its ICE
// credentials and DTLS fingerprint.
func parseSubscribeAnswer(raw string, tracks []*track) (ice.Credentials, string, error) {
	d, err := sdpmodel.Parse([]byte(raw))
	if err != nil {
		return ice.Credentials{}, "", fmt.Errorf("parse subscribe answer: %w", err)
	}
	var creds ice.Credentials
	var fingerprint string
	for _, t := range tracks {
		m, ok := d.MediaByMid(t.mid)
		if !ok {
			return creds, "", fmt.Errorf("subscribe answer has no mid %q", t.mid)
		}
		if m.Rejected() {
			return creds, "", fmt.Errorf("subscribe answer rejects mid %q", t.mid)
		}
		if m.Setup != sdpmodel.SetupActive {
			return creds, "", fmt.Errorf("subscribe answer has a=setup:%s, the server is passive", m.Setup)
		}
		if len(m.Fingerprints) == 0 || m.ICE.Ufrag == "" || m.ICE.Pwd == "" {
			return creds, "", errors.New("subscribe answer lacks ICE credentials or fingerprint")
		}
		if fingerprint == "" {
			creds = ice.Credentials{Ufrag: m.ICE.Ufrag, Pwd: m.ICE.Pwd}
			fingerprint = m.Fingerprints[0].Algorithm + " " + m.Fingerprints[0].Value
		}
	}
	if fingerprint == "" {
		return creds, "", errors.New("subscribe answer has no media")
	}
	return creds, fingerprint, nil
}
