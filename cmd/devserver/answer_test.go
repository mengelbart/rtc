package main

import (
	"strings"
	"testing"

	"github.com/mengelbart/webrtc-go/internal/ice"
	"github.com/pion/sdp/v3"
)

// chromeLikeOffer is a trimmed publish offer in the shape Chrome sends with max-bundle.
const chromeLikeOffer = "v=0\r\n" +
	"o=- 4611731400430051336 2 IN IP4 127.0.0.1\r\n" +
	"s=-\r\n" +
	"t=0 0\r\n" +
	"a=group:BUNDLE 0 1\r\n" +
	"a=extmap-allow-mixed\r\n" +
	"a=msid-semantic: WMS stream\r\n" +
	"m=audio 9 UDP/TLS/RTP/SAVPF 111 63 9 0 8 13 110 126\r\n" +
	"c=IN IP4 0.0.0.0\r\n" +
	"a=rtcp:9 IN IP4 0.0.0.0\r\n" +
	"a=ice-ufrag:remU\r\n" +
	"a=ice-pwd:remotepasswordremotepassword\r\n" +
	"a=ice-options:trickle\r\n" +
	"a=fingerprint:sha-256 11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00\r\n" +
	"a=setup:actpass\r\n" +
	"a=mid:0\r\n" +
	"a=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid\r\n" +
	"a=sendonly\r\n" +
	"a=msid:stream audio\r\n" +
	"a=rtcp-mux\r\n" +
	"a=rtpmap:111 opus/48000/2\r\n" +
	"a=rtcp-fb:111 transport-cc\r\n" +
	"a=fmtp:111 minptime=10;useinbandfec=1\r\n" +
	"a=rtpmap:63 red/48000/2\r\n" +
	"a=rtpmap:9 G722/8000\r\n" +
	"a=rtpmap:0 PCMU/8000\r\n" +
	"a=rtpmap:8 PCMA/8000\r\n" +
	"a=rtpmap:13 CN/8000\r\n" +
	"a=rtpmap:110 telephone-event/48000\r\n" +
	"a=rtpmap:126 telephone-event/8000\r\n" +
	"m=video 9 UDP/TLS/RTP/SAVPF 96 97 102 103\r\n" +
	"c=IN IP4 0.0.0.0\r\n" +
	"a=rtcp:9 IN IP4 0.0.0.0\r\n" +
	"a=ice-ufrag:remU\r\n" +
	"a=ice-pwd:remotepasswordremotepassword\r\n" +
	"a=ice-options:trickle\r\n" +
	"a=fingerprint:sha-256 11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00\r\n" +
	"a=setup:actpass\r\n" +
	"a=mid:1\r\n" +
	"a=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid\r\n" +
	"a=sendonly\r\n" +
	"a=msid:stream video\r\n" +
	"a=rtcp-mux\r\n" +
	"a=rtcp-rsize\r\n" +
	"a=rtpmap:96 VP8/90000\r\n" +
	"a=rtcp-fb:96 nack\r\n" +
	"a=rtpmap:97 rtx/90000\r\n" +
	"a=fmtp:97 apt=96\r\n" +
	"a=rtpmap:102 H264/90000\r\n" +
	"a=fmtp:102 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f\r\n" +
	"a=rtpmap:103 rtx/90000\r\n" +
	"a=fmtp:103 apt=102\r\n" +
	"a=rid:q send\r\n" +
	"a=rid:h send\r\n" +
	"a=rid:f send\r\n" +
	"a=simulcast:send q;h;f\r\n"

func TestParseOffer(t *testing.T) {
	o, err := parseOffer(chromeLikeOffer)
	if err != nil {
		t.Fatal(err)
	}
	if o.ICE != (ice.Credentials{Ufrag: "remU", Pwd: "remotepasswordremotepassword"}) {
		t.Errorf("ICE credentials %+v", o.ICE)
	}
	if !strings.HasPrefix(o.Fingerprint, "sha-256 11:22") {
		t.Errorf("fingerprint %q", o.Fingerprint)
	}
	if len(o.Media) != 2 {
		t.Fatalf("got %d media", len(o.Media))
	}
	audio, video := o.Media[0], o.Media[1]
	if audio.Codec == nil || audio.Codec.PT != "111" || audio.Codec.Fmtp != "minptime=10;useinbandfec=1" {
		t.Errorf("audio codec %+v", audio.Codec)
	}
	if video.Codec == nil || video.Codec.PT != "96" || video.Codec.Rtpmap != "VP8/90000" {
		t.Errorf("video codec %+v", video.Codec)
	}
	if audio.MidExtID != 4 || audio.Direction != "sendonly" || video.Mid != "1" {
		t.Errorf("media %+v %+v", audio, video)
	}
}

func TestBuildAnswer(t *testing.T) {
	o, err := parseOffer(chromeLikeOffer)
	if err != nil {
		t.Fatal(err)
	}
	o.Media = append(o.Media, offerMedia{Kind: "application", Proto: "UDP/DTLS/SCTP", Mid: "2"})
	answer, err := buildAnswer(o, answerParams{
		ICE:         ice.Credentials{Ufrag: "locU", Pwd: "localpasswordlocalpassword"},
		Candidates:  []string{"1 1 udp 2130706431 192.0.2.1 50000 typ host"},
		Fingerprint: "sha-256 AB:CD",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"a=group:BUNDLE 0 1\r\n",
		"a=ice-lite\r\n",
		"a=ice-ufrag:locU\r\n",
		"a=setup:passive\r\n",
		"a=recvonly\r\n",
		"a=fingerprint:sha-256 AB:CD\r\n",
		"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n",
		"m=video 9 UDP/TLS/RTP/SAVPF 96\r\n",
		"a=rtpmap:96 VP8/90000\r\n",
		"a=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid\r\n",
		"a=candidate:1 1 udp 2130706431 192.0.2.1 50000 typ host\r\n",
		"m=application 0 UDP/DTLS/SCTP webrtc-datachannel\r\n",
	} {
		if !strings.Contains(answer, want) {
			t.Errorf("answer lacks %q", want)
		}
	}
	if n := strings.Count(answer, "a=candidate:"); n != 1 {
		t.Errorf("got %d candidate lines, want 1", n)
	}
	var s sdp.SessionDescription
	if err := s.UnmarshalString(answer); err != nil {
		t.Fatalf("answer does not parse: %v\n%s", err, answer)
	}
	if len(s.MediaDescriptions) != 3 {
		t.Errorf("got %d m-lines", len(s.MediaDescriptions))
	}
}

func TestParseOfferErrors(t *testing.T) {
	if _, err := parseOffer("v=0\r\no=- 1 2 IN IP4 0.0.0.0\r\ns=-\r\nt=0 0\r\n"); err == nil {
		t.Error("expected error for offer without ICE credentials")
	}
	if _, err := parseOffer(strings.ReplaceAll(chromeLikeOffer, "a=setup:actpass", "a=setup:passive")); err == nil {
		t.Error("expected error for passive offer")
	}
	o, err := parseOffer(strings.ReplaceAll(chromeLikeOffer, "VP8", "XYZ"))
	if err != nil {
		t.Fatal(err)
	}
	if o.Media[1].Codec == nil || o.Media[1].Codec.PT != "102" {
		t.Errorf("fallback codec %+v", o.Media[1].Codec)
	}
}
