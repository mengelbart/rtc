package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/transport"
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
	"a=extmap:5 http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01\r\n" +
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
	"a=extmap:5 http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01\r\n" +
	"a=sendonly\r\n" +
	"a=msid:stream video\r\n" +
	"a=rtcp-mux\r\n" +
	"a=rtcp-rsize\r\n" +
	"a=rtpmap:96 VP8/90000\r\n" +
	"a=rtcp-fb:96 transport-cc\r\n" +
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

var testParams = transport.Parameters{
	ICEUfrag:     "locU",
	ICEPassword:  "localpasswordlocalpassword",
	ICELite:      true,
	Fingerprints: []transport.Fingerprint{{Algorithm: "sha-256", Value: "AB:CD"}},
	Candidates:   []string{"1 1 udp 2130706431 192.0.2.1 50000 typ host"},
}

func TestParseOffer(t *testing.T) {
	o, err := parseOffer(chromeLikeOffer)
	if err != nil {
		t.Fatal(err)
	}
	if o.Remote.ICEUfrag != "remU" || o.Remote.ICEPassword != "remotepasswordremotepassword" {
		t.Errorf("ICE credentials %+v", o.Remote)
	}
	if len(o.Remote.Fingerprints) != 1 || o.Remote.Fingerprints[0].Algorithm != "sha-256" || !strings.HasPrefix(o.Remote.Fingerprints[0].Value, "11:22") {
		t.Errorf("fingerprints %+v", o.Remote.Fingerprints)
	}
	if len(o.Media) != 2 {
		t.Fatalf("got %d media", len(o.Media))
	}
	audio, video := o.Media[0], o.Media[1]
	if audio.Codec == nil || audio.Codec.PayloadType != 111 || audio.Codec.Fmtp != "minptime=10;useinbandfec=1" {
		t.Errorf("audio codec %+v", audio.Codec)
	}
	if video.Codec == nil || video.Codec.PayloadType != 96 || video.Codec.Name != "VP8" {
		t.Errorf("video codec %+v", video.Codec)
	}
	if audio.MidExtID != 4 || audio.Direction != jsep.DirectionSendOnly || video.Mid != "1" {
		t.Errorf("media %+v %+v", audio, video)
	}
}

func TestParseOfferErrors(t *testing.T) {
	if _, err := parseOffer("v=0\r\no=- 1 2 IN IP4 0.0.0.0\r\ns=-\r\nt=0 0\r\n"); err == nil {
		t.Error("expected error for offer without media")
	}
	passive, err := parseOffer(strings.ReplaceAll(chromeLikeOffer, "a=setup:actpass", "a=setup:passive"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildAnswer(passive, testParams); !errors.Is(err, jsep.ErrSetupRole) {
		t.Errorf("answer to passive offer: %v, want ErrSetupRole", err)
	}
	o, err := parseOffer(strings.ReplaceAll(chromeLikeOffer, "VP8", "XYZ"))
	if err != nil {
		t.Fatal(err)
	}
	if o.Media[1].Codec == nil || o.Media[1].Codec.PayloadType != 102 {
		t.Errorf("fallback codec %+v", o.Media[1].Codec)
	}
}

func TestBuildAnswerRules(t *testing.T) {
	o, err := parseOffer(chromeLikeOffer)
	if err != nil {
		t.Fatal(err)
	}
	dc := *o.Media[1].Section
	dc.Mid, dc.Kind, dc.Protocol, dc.Codecs = "2", jsep.KindApplication, jsep.ProtocolSCTP, nil
	o.desc.Sections = append(o.desc.Sections, &dc)
	o.Media = append(o.Media, &offerMedia{Section: &dc})
	answer, err := buildAnswer(o, testParams)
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
		"m=video 9 UDP/TLS/RTP/SAVPF 96 97\r\n",
		"a=rtpmap:96 VP8/90000\r\n",
		"a=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid\r\n",
		"a=extmap:5 http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01\r\n",
		"a=rtcp-fb:96 transport-cc\r\n",
		"a=rtcp-fb:111 transport-cc\r\n",
		"a=candidate:1 1 udp 2130706431 192.0.2.1 50000 typ host\r\n",
		"m=application 0 UDP/DTLS/SCTP webrtc-datachannel\r\n",
		"a=rid:q recv\r\n",
		"a=simulcast:recv q;h;f\r\n",
	} {
		if !strings.Contains(answer, want) {
			t.Errorf("answer lacks %q", want)
		}
	}
	if n := strings.Count(answer, "a=candidate:"); n != 1 {
		t.Errorf("got %d candidate lines, want 1", n)
	}
}

// TestFixtureAnswers builds an answer for every browser offer and checks it against the negotiation rules.
func TestFixtureAnswers(t *testing.T) {
	files, err := filepath.Glob("../../testdata/sdp/*.sdp")
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			o, err := parseOffer(string(raw))
			if err != nil {
				t.Fatal(err)
			}
			answer, err := buildAnswer(o, testParams)
			if err != nil {
				t.Fatal(err)
			}
			d, err := jsep.Parse(answer)
			if err != nil {
				t.Fatalf("answer does not parse: %v\n%s", err, answer)
			}
			if len(d.Sections) != len(o.Media) {
				t.Fatalf("answer has %d sections, offer %d", len(d.Sections), len(o.Media))
			}
			if len(d.Bundle) != 1 {
				t.Fatalf("bundle %v", d.Bundle)
			}
			active := 0
			for i, m := range d.Sections {
				om := o.Media[i]
				if m.Mid != om.Mid {
					t.Errorf("section %d mid %q, offer %q", i, m.Mid, om.Mid)
				}
				if !om.accepted() {
					if !m.Rejected {
						t.Errorf("mid %q should be rejected", m.Mid)
					}
					continue
				}
				active++
				if m.Setup != jsep.SetupPassive || !m.RTCPMux || m.ICE.Ufrag != "locU" {
					t.Errorf("mid %q transport %+v", m.Mid, m)
				}
				want := 1
				if om.Kind == jsep.KindVideo && om.RTX != nil {
					want = 2
				}
				if len(m.Codecs) != want || m.Codecs[0].PayloadType != om.Codec.PayloadType || m.Codecs[0].Name != om.Codec.Name {
					t.Errorf("mid %q codecs %+v, offered %+v", m.Mid, m.Codecs, om.Codec)
				}
				if want := answerDirection(om.Direction); m.Direction != want {
					t.Errorf("mid %q direction %s, want %s", m.Mid, m.Direction, want)
				}
				if id, ok := m.HeaderExtensionID(jsep.ExtMid); ok != (om.MidExtID != 0) || id != om.MidExtID {
					t.Errorf("mid %q mid extension %d", m.Mid, id)
				}
				if (om.Simulcast != nil) != (m.Simulcast != nil) {
					t.Errorf("mid %q simulcast offered %v, answered %v", m.Mid, om.Simulcast, m.Simulcast)
				}
				if m.Simulcast != nil {
					if _, ok := m.HeaderExtensionID(jsep.ExtRID); !ok {
						t.Errorf("mid %q simulcast without rid extension", m.Mid)
					}
					if len(m.Simulcast.Recv) != len(om.Simulcast.Send) || len(m.Simulcast.Send) != 0 {
						t.Errorf("mid %q simulcast %+v", m.Mid, m.Simulcast)
					}
				}
			}
			if active == 0 || len(d.Bundle[0]) != active {
				t.Errorf("%d active sections, bundle %v", active, d.Bundle[0])
			}
			if n := strings.Count(answer, "a=candidate:"); n != 1 {
				t.Errorf("got %d candidate lines, want 1", n)
			}
		})
	}
}

// testSections returns the subscriber sections for the tracks of chromeLikeOffer.
func testSections(t *testing.T) []*section {
	t.Helper()
	o, err := parseOffer(chromeLikeOffer)
	if err != nil {
		t.Fatal(err)
	}
	var out []*section
	for i, tr := range newPublisher("a", slog.New(slog.DiscardHandler), o).tracks {
		out = append(out, &section{mid: strconv.Itoa(i), kind: tr.kind, down: newDownTrack(slog.New(slog.DiscardHandler), tr, nil)})
	}
	return out
}

func TestSubscribeOffer(t *testing.T) {
	sections := testSections(t)
	offerSDP, err := jsep.Offer(subscribeOffer(sections, testParams))
	if err != nil {
		t.Fatal(err)
	}
	d, err := jsep.Parse(offerSDP)
	if err != nil {
		t.Fatalf("%v\n%s", err, offerSDP)
	}
	if len(d.Sections) != 2 || len(d.Bundle) != 1 || len(d.Bundle[0]) != 2 {
		t.Fatalf("media %d bundle %v", len(d.Sections), d.Bundle)
	}
	for i, m := range d.Sections {
		down := sections[i].down
		if m.Mid != sections[i].mid || m.Direction != jsep.DirectionSendOnly || m.Setup != jsep.SetupActPass || !m.RTCPMux {
			t.Errorf("section %d: %+v", i, m)
		}
		if len(m.SSRCs) == 0 || m.SSRCs[0].SSRC != down.ssrc {
			t.Errorf("section %d ssrcs %+v", i, m.SSRCs)
		}
		if _, ok := m.HeaderExtensionID(jsep.ExtTransportCC); !ok {
			t.Errorf("section %d without transport-cc", i)
		}
	}
	video := d.Sections[1]
	want := []jsep.SSRCGroup{{Semantics: "FID", SSRCs: []uint32{sections[1].down.ssrc, sections[1].down.rtxSSRC}}}
	if len(video.Codecs) != 2 || !reflect.DeepEqual(video.SSRCGroups, want) {
		t.Errorf("video codecs %+v groups %+v", video.Codecs, video.SSRCGroups)
	}

	sections[1].down = nil
	l := subscribeOffer(sections, testParams)
	if m := l.Media[1]; m.Direction != jsep.DirectionInactive || len(m.SSRCs) != 0 {
		t.Errorf("removed track %+v", m)
	}
}

func TestParseSubscribeAnswer(t *testing.T) {
	offer := subscribeOffer(testSections(t), testParams)
	answer := func(setup string) string {
		return "v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\na=group:BUNDLE 0 1\r\n" +
			"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\nc=IN IP4 0.0.0.0\r\na=mid:0\r\na=ice-ufrag:u\r\na=ice-pwd:pppppppppppppppppppppp\r\na=fingerprint:sha-256 AA:BB\r\na=setup:" + setup + "\r\na=recvonly\r\na=rtcp-mux\r\na=rtpmap:111 opus/48000/2\r\n" +
			"m=video 9 UDP/TLS/RTP/SAVPF 96\r\nc=IN IP4 0.0.0.0\r\na=mid:1\r\na=ice-ufrag:u\r\na=ice-pwd:pppppppppppppppppppppp\r\na=fingerprint:sha-256 AA:BB\r\na=setup:" + setup + "\r\na=recvonly\r\na=rtcp-mux\r\na=rtpmap:96 VP8/90000\r\n"
	}
	a, err := parseSubscribeAnswer(answer("active"), offer)
	remote, role := a.remote, a.role
	if err != nil || role != transport.DTLSServer || remote.ICEUfrag != "u" || len(remote.Fingerprints) != 1 || remote.Fingerprints[0] != (transport.Fingerprint{Algorithm: "sha-256", Value: "AA:BB"}) {
		t.Fatalf("got %+v %v %v", remote, role, err)
	}
	if a, err := parseSubscribeAnswer(answer("passive"), offer); err != nil || a.role != transport.DTLSClient {
		t.Errorf("passive answer: role %v, err %v", a.role, err)
	}
	if _, err := parseSubscribeAnswer(answer("actpass"), offer); err == nil {
		t.Error("expected error for actpass answer")
	}
}

// withCCFB adds CCFB to the first n sections of an SDP.
func withCCFB(sdp string, n int) string {
	return strings.Replace(sdp, "a=rtcp-mux\r\n", "a=rtcp-mux\r\na=rtcp-fb:* ack ccfb\r\n", n)
}

func TestAnswerPicksOneFeedback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		offer string
		want  bool
	}{
		{"transport-cc", chromeLikeOffer, false},
		{"CCFB on one section", withCCFB(chromeLikeOffer, 1), false},
		{"CCFB on another codec", strings.Replace(withCCFB(chromeLikeOffer, 1), "a=rtpmap:102 H264/90000\r\n", "a=rtpmap:102 H264/90000\r\na=rtcp-fb:102 ack ccfb\r\n", 1), false},
		{"both", withCCFB(chromeLikeOffer, 2), true},
		{"CCFB", strings.ReplaceAll(withCCFB(chromeLikeOffer, 2), " transport-cc", " x"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := parseOffer(tc.offer)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := buildAnswer(o, testParams)
			if err != nil {
				t.Fatal(err)
			}
			d, err := jsep.Parse(answer)
			if err != nil {
				t.Fatal(err)
			}
			for i, s := range d.Sections {
				_, ext := s.HeaderExtensionID(jsep.ExtTransportCC)
				if got := s.HasFeedback(jsep.FeedbackCCFB); got != tc.want {
					t.Errorf("section %d accepts CCFB: %v, want %v", i, got, tc.want)
				}
				if tcc := s.HasFeedback(jsep.FeedbackTransportCC); tcc == tc.want || ext == tc.want {
					t.Errorf("section %d accepts transport-cc: feedback %v, extension %v, want %v", i, tcc, ext, !tc.want)
				}
			}
		})
	}
}

func TestSubscribeAnswerCCFB(t *testing.T) {
	offer := subscribeOffer(testSections(t), testParams)
	sdp, err := jsep.Offer(offer)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(sdp, "a=rtcp-fb:* ack ccfb\r\n"); n != 2 {
		t.Fatalf("CCFB offered on %d of 2 sections", n)
	}
	answer := browserAnswer(t, sdp, "u", "pppppppppppppppppppppp", "sha-256 AA:BB", true)
	for sections, want := range []bool{false, false, true} {
		a, err := parseSubscribeAnswer(withCCFB(answer, sections), offer)
		if err != nil {
			t.Fatal(err)
		}
		if a.ccfb != want || !a.transportCC {
			t.Errorf("CCFB on %d sections: ccfb %v, transport-cc %v, want ccfb %v", sections, a.ccfb, a.transportCC, want)
		}
	}
}

func TestSubscriberFeedbackFormat(t *testing.T) {
	offer := subscribeOffer(testSections(t), testParams)
	sdp, err := jsep.Offer(offer)
	if err != nil {
		t.Fatal(err)
	}
	full := withCCFB(browserAnswer(t, sdp, "u", "pppppppppppppppppppppp", "sha-256 AA:BB", true), 2)
	noRTX := strings.NewReplacer("SAVPF 96 97", "SAVPF 96", "a=rtpmap:97 rtx/90000\r\n", "").Replace(full)
	for _, tc := range []struct {
		name, answer string
		want         bool
	}{
		{"RTX", full, true},
		{"no RTX", noRTX, false},
		{"no RTX or transport-cc", strings.ReplaceAll(noRTX, "a=extmap:2 "+jsep.ExtTransportCC+"\r\n", ""), true},
	} {
		a, err := parseSubscribeAnswer(tc.answer, offer)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := a.useCCFB(); got != tc.want {
			t.Errorf("%s: use CCFB %v, want %v", tc.name, got, tc.want)
		}
	}
}
