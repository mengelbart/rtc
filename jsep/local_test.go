package jsep

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mengelbart/rtc/transport"
)

var testParams = transport.Parameters{
	ICEUfrag:     "locU",
	ICEPassword:  "localpasswordlocalpassword",
	ICELite:      true,
	Fingerprints: []transport.Fingerprint{{Algorithm: "sha-256", Value: "AB:CD"}},
	Candidates:   []string{"1 1 udp 2130706431 192.0.2.1 50000 typ host"},
}

// answerLocal accepts every section of d with the default codecs and
// extensions, receiving what d sends and sending what d receives.
func answerLocal(d *Description) Local {
	l := Local{Transport: testParams}
	for _, s := range d.Sections {
		m := Media{Mid: s.Mid, Kind: s.Kind, Protocol: s.Protocol, Rejected: s.Rejected}
		if s.Kind == KindApplication {
			m.SCTPPort = s.SCTPPort
			m.MaxMessageSize = s.MaxMessageSize
		} else if !s.Rejected {
			m.Codecs = MatchCodecs(s.Codecs, DefaultCodecs(s.Kind))
			m.HeaderExtensions = MatchHeaderExtensions(s.HeaderExtensions, DefaultHeaderExtensions(s.Kind))
			m.RTCPRsize = s.RTCPRsize
			switch s.Direction {
			case DirectionSendOnly:
				m.Direction = DirectionRecvOnly
			case DirectionRecvOnly:
				m.Direction = DirectionSendOnly
			default:
				m.Direction = s.Direction
			}
			for _, r := range s.RIDs {
				dir := "recv"
				if r.Direction == "recv" {
					dir = "send"
				}
				m.RIDs = append(m.RIDs, RID{ID: r.ID, Direction: dir})
			}
			if s.Simulcast != nil {
				m.Simulcast = &Simulcast{Send: s.Simulcast.Recv, Recv: s.Simulcast.Send}
			}
		}
		l.Media = append(l.Media, m)
	}
	return l
}

// normalize fills the defaults Offer and Answer write for empty fields.
func normalize(m Media) Media {
	m.Protocol = protocol(&m)
	if m.Kind == KindApplication {
		if m.SCTPPort == 0 {
			m.SCTPPort = 5000
		}
	} else {
		m.Direction = direction(&m)
	}
	return m
}

// checkRoundTrip parses sdp and compares it with l.
func checkRoundTrip(t *testing.T, sdp string, l Local, setup Setup) *Description {
	t.Helper()
	d, err := Parse(sdp)
	if err != nil {
		t.Fatalf("Parse: %v\n%s", err, sdp)
	}
	if len(d.Sections) != len(l.Media) {
		t.Fatalf("%d sections, want %d", len(d.Sections), len(l.Media))
	}
	if got := d.Transport(); got.ICEUfrag != l.Transport.ICEUfrag || !reflect.DeepEqual(got.Fingerprints, l.Transport.Fingerprints) ||
		!reflect.DeepEqual(got.Candidates, l.Transport.Candidates) || got.ICELite != l.Transport.ICELite {
		t.Errorf("Transport = %+v, want %+v", got, l.Transport)
	}
	var bundle []string
	for i, s := range d.Sections {
		want := normalize(l.Media[i])
		if s.Rejected != want.Rejected || s.Mid != want.Mid {
			t.Errorf("section %d: mid %q rejected %v, want %q %v", i, s.Mid, s.Rejected, want.Mid, want.Rejected)
			continue
		}
		if s.Rejected {
			continue
		}
		bundle = append(bundle, s.Mid)
		if !reflect.DeepEqual(s.Media, want) {
			t.Errorf("section %d:\n got %+v\nwant %+v", i, s.Media, want)
		}
		if s.Setup != setup || s.ICE.Pwd != l.Transport.ICEPassword || (s.Kind != KindApplication && !s.RTCPMux) {
			t.Errorf("section %d transport: setup %s rtcp-mux %v", i, s.Setup, s.RTCPMux)
		}
	}
	if !reflect.DeepEqual(d.Bundle, [][]string{bundle}) {
		t.Errorf("Bundle = %v, want [%v]", d.Bundle, bundle)
	}
	if n := strings.Count(sdp, "a=candidate:"); n != len(l.Transport.Candidates) {
		t.Errorf("%d candidate lines, want %d", n, len(l.Transport.Candidates))
	}
	return d
}

func TestFixtureAnswers(t *testing.T) {
	for _, path := range glob(t, "*.sdp") {
		t.Run(filepath.Base(path), func(t *testing.T) {
			offer, err := Parse(readFixture(t, path))
			if err != nil {
				t.Fatal(err)
			}
			if err := DefaultRules.Check(offer); err != nil {
				t.Fatal(err)
			}
			l := answerLocal(offer)
			answer, err := Answer(offer, l)
			if err != nil {
				t.Fatal(err)
			}
			d := checkRoundTrip(t, answer, l, SetupPassive)
			for _, s := range d.Sections {
				if s.Kind == KindApplication || s.Rejected {
					continue
				}
				if len(s.Codecs) == 0 {
					t.Errorf("mid %s: no codec matched", s.Mid)
				}
				// Offers that signal their SSRCs (pion) may omit the mid extension.
				if o, _ := offer.Section(s.Mid); o != nil && len(o.SSRCs) > 0 {
					continue
				}
				if _, ok := s.HeaderExtensionID(ExtMid); !ok {
					t.Errorf("mid %s: no mid extension", s.Mid)
				}
			}
			// The answer, seen from the browser with the roles swapped, is accepted.
			browser := strings.ReplaceAll(answer, "a=setup:passive", "a=setup:active")
			if bd, err := Parse(browser); err != nil || DefaultRules.Check(bd) != nil {
				t.Errorf("answer as remote description: %v %v", err, DefaultRules.Check(bd))
			}
		})
	}
}

// subscriberLocal is a server offer with one sendonly track per kind and a data channel.
func subscriberLocal() Local {
	l := Local{Transport: testParams, SessionID: 42, SessionVersion: 3}
	for i, k := range []Kind{KindAudio, KindVideo} {
		mid := string(rune('0' + i))
		ssrc := uint32(1000 + i)
		m := Media{
			Mid:              mid,
			Kind:             k,
			Direction:        DirectionSendOnly,
			MSID:             []string{"s", "t" + mid},
			Codecs:           DefaultCodecs(k),
			HeaderExtensions: DefaultHeaderExtensions(k),
			SSRCs:            []SSRC{{SSRC: ssrc, CNAME: "cn", MSID: "s t" + mid}},
		}
		if k == KindVideo {
			m.RTCPRsize = true
			m.SSRCs = append(m.SSRCs, SSRC{SSRC: 2000, CNAME: "cn", MSID: "s t" + mid})
			m.SSRCGroups = []SSRCGroup{{Semantics: "FID", SSRCs: []uint32{ssrc, 2000}}}
		}
		l.Media = append(l.Media, m)
	}
	l.Media = append(l.Media,
		Media{Mid: "2", Kind: KindVideo, Rejected: true},
		Media{Mid: "3", Kind: KindApplication, MaxMessageSize: 262144},
		Media{Mid: "4", Kind: KindVideo, Direction: DirectionRecvOnly, Codecs: DefaultCodecs(KindVideo),
			HeaderExtensions: DefaultHeaderExtensions(KindVideo),
			RIDs:             []RID{{ID: "lo", Direction: "recv"}, {ID: "hi", Direction: "recv", Params: "max-width=1280"}},
			Simulcast:        &Simulcast{Recv: [][]SimulcastStream{{{RID: "lo"}}, {{RID: "hi", Paused: true}}}}},
	)
	return l
}

func TestOfferRoundTrip(t *testing.T) {
	l := subscriberLocal()
	offer, err := Offer(l)
	if err != nil {
		t.Fatal(err)
	}
	d := checkRoundTrip(t, offer, l, SetupActPass)
	if err := DefaultRules.Check(d); err != nil {
		t.Errorf("offer fails DefaultRules: %v", err)
	}
	if !strings.Contains(offer, "o=- 42 3 IN IP4") || !strings.Contains(offer, "a=end-of-candidates") {
		t.Errorf("offer:\n%s", offer)
	}

	// A browser answer, built with the roles swapped, passes CheckAnswer.
	browser := answerLocal(d)
	browser.Transport.ICELite = false
	answer, err := Answer(d, browser)
	if err != nil {
		t.Fatal(err)
	}
	ad, err := Parse(strings.ReplaceAll(answer, "a=setup:passive", "a=setup:active"))
	if err != nil {
		t.Fatal(err)
	}
	if role, err := CheckAnswer(l, ad); err != nil || role != transport.DTLSServer {
		t.Errorf("CheckAnswer of active answer = %v, %v, want server", role, err)
	}
	pd, _ := Parse(answer)
	if role, err := CheckAnswer(l, pd); err != nil || role != transport.DTLSClient {
		t.Errorf("CheckAnswer of passive answer = %v, %v, want client", role, err)
	}
	xd, _ := Parse(strings.ReplaceAll(answer, "a=setup:passive", "a=setup:actpass"))
	if _, err := CheckAnswer(l, xd); !errors.Is(err, ErrSetupRole) {
		t.Errorf("CheckAnswer of actpass answer = %v, want ErrSetupRole", err)
	}
	md, _ := Parse(answer)
	md.Sections[1].Setup = SetupActive
	if _, err := CheckAnswer(l, md); !errors.Is(err, ErrSetupRole) {
		t.Errorf("CheckAnswer of mixed roles = %v, want ErrSetupRole", err)
	}
	ad.Sections = ad.Sections[1:]
	if _, err := CheckAnswer(l, ad); !errors.Is(err, ErrIncompatible) {
		t.Errorf("CheckAnswer with missing section = %v, want ErrIncompatible", err)
	}
}

func TestRTCPMuxPayloadTypes(t *testing.T) {
	for _, tc := range []struct {
		pt   uint8
		want error
	}{
		{63, nil},
		{64, ErrRTCPMuxPayloadType},
		{95, ErrRTCPMuxPayloadType},
		{96, nil},
	} {
		t.Run(strconv.Itoa(int(tc.pt)), func(t *testing.T) {
			l := Local{Transport: testParams, Media: []Media{{
				Mid:    "audio",
				Kind:   KindAudio,
				Codecs: []Codec{{PayloadType: tc.pt, Name: "opus", ClockRate: 48000, Channels: 2}},
			}}}
			if _, err := Offer(l); !errors.Is(err, tc.want) {
				t.Errorf("Offer error = %v, want %v", err, tc.want)
			}
			// Bypass local validation to exercise DefaultRules with every payload type.
			remote, err := Parse(write(l, SetupActPass))
			if err != nil {
				t.Fatal(err)
			}
			if err := DefaultRules.Check(remote); !errors.Is(err, tc.want) {
				t.Errorf("DefaultRules.Check error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestOfferInvalid(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*Local)
	}{
		{"no credentials", func(l *Local) { l.Transport.ICEPassword = "" }},
		{"no fingerprint", func(l *Local) { l.Transport.Fingerprints = nil }},
		{"no mid", func(l *Local) { l.Media[0].Mid = "" }},
		{"duplicate mid", func(l *Local) { l.Media[1].Mid = "0" }},
		{"no codecs", func(l *Local) { l.Media[0].Codecs = nil }},
		{"duplicate payload type", func(l *Local) { l.Media[1].Codecs[2].PayloadType = 96 }},
		{"unknown apt", func(l *Local) { l.Media[1].Codecs[1].Fmtp = "apt=55" }},
		{"extension id", func(l *Local) { l.Media[0].HeaderExtensions[0].ID = 0 }},
		{"extension id in bundle", func(l *Local) { l.Media[1].HeaderExtensions[0].ID = 9 }},
		{"simulcast rid", func(l *Local) { l.Media[4].RIDs = l.Media[4].RIDs[:1] }},
		{"kind", func(l *Local) { l.Media[0].Kind = "text" }},
		{"all rejected", func(l *Local) {
			for i := range l.Media {
				l.Media[i].Rejected = true
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := subscriberLocal()
			tc.modify(&l)
			if _, err := Offer(l); !errors.Is(err, ErrInvalidLocal) {
				t.Fatalf("Offer error = %v, want ErrInvalidLocal", err)
			}
		})
	}
}

func TestAnswerIncompatible(t *testing.T) {
	offer := parseFixture(t, "chrome-131-simulcast.sdp")
	for _, tc := range []struct {
		name   string
		modify func(*Local)
		want   error
	}{
		{"section count", func(l *Local) { l.Media = l.Media[1:] }, ErrIncompatible},
		{"mid", func(l *Local) { l.Media[1].Mid = "x" }, ErrIncompatible},
		{"kind", func(l *Local) { l.Media[0].Kind = KindVideo; l.Media[0].Codecs = DefaultCodecs(KindVideo) }, ErrIncompatible},
		{"payload type", func(l *Local) { l.Media[1].Codecs = l.Media[1].Codecs[:1]; l.Media[1].Codecs[0].PayloadType = 120 }, ErrIncompatible},
		{"codec name", func(l *Local) { l.Media[1].Codecs[0].Name = "VP9" }, ErrIncompatible},
		{"extension id", func(l *Local) {
			for i, e := range l.Media[1].HeaderExtensions {
				if e.URI == ExtRID {
					l.Media[1].HeaderExtensions[i].ID = 14
				}
			}
		}, ErrIncompatible},
		{"direction", func(l *Local) { l.Media[1].Direction = DirectionSendOnly }, ErrIncompatible},
		{"rid", func(l *Local) {
			m := &l.Media[1]
			for i := range m.RIDs {
				m.RIDs[i].Direction = "send"
			}
			m.Simulcast = &Simulcast{Send: m.Simulcast.Recv}
		}, ErrIncompatible},
		{"invalid local", func(l *Local) { l.Media[1].Codecs = nil }, ErrInvalidLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := answerLocal(offer)
			tc.modify(&l)
			if _, err := Answer(offer, l); !errors.Is(err, tc.want) {
				t.Fatalf("Answer error = %v, want %v", err, tc.want)
			}
		})
	}

	t.Run("passive offer", func(t *testing.T) {
		d, err := Parse(strings.ReplaceAll(readFixture(t, filepath.Join(fixtures, "chrome-131-simulcast.sdp")), "a=setup:actpass", "a=setup:passive"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Answer(d, answerLocal(d)); !errors.Is(err, ErrSetupRole) {
			t.Fatalf("Answer error = %v, want ErrSetupRole", err)
		}
	})
	t.Run("rejected offer", func(t *testing.T) {
		d := parseFixture(t, "chrome-131-simulcast.sdp")
		l := answerLocal(d)
		d.Sections[0].Rejected = true
		if _, err := Answer(d, l); !errors.Is(err, ErrIncompatible) {
			t.Fatalf("Answer error = %v, want ErrIncompatible", err)
		}
	})
}

func TestMatchCodecs(t *testing.T) {
	video := sectionByMid(t, parseFixture(t, "chrome-131-audio-video.sdp"), "1")
	got := MatchCodecs(video.Codecs, DefaultCodecs(KindVideo))
	var pts []uint8
	for _, c := range got {
		pts = append(pts, c.PayloadType)
	}
	h264, _ := video.Codec(pts[1])
	if len(got) != 4 || got[0].Name != "VP8" || h264.Name != "H264" || !strings.Contains(h264.Fmtp, "packetization-mode=1") || !strings.Contains(h264.Fmtp, "42e01f") {
		t.Fatalf("matched %+v", got)
	}
	for _, c := range got[2:] {
		if apt, ok := APT(c); !ok || (apt != pts[0] && apt != pts[1]) {
			t.Errorf("rtx %+v does not repair a matched codec", c)
		}
	}
	if want := []string{FeedbackTransportCC, FeedbackNACK, FeedbackPLI}; !reflect.DeepEqual(got[0].Feedback, want) {
		t.Errorf("VP8 feedback %v, want %v", got[0].Feedback, want)
	}

	noRTX := MatchCodecs(video.Codecs, DefaultCodecs(KindVideo)[:1])
	if len(noRTX) != 1 || noRTX[0].Name != "VP8" {
		t.Errorf("without rtx: %+v", noRTX)
	}
}

func TestMatchHeaderExtensions(t *testing.T) {
	offered := []HeaderExtension{{ID: 4, URI: ExtMid}, {ID: 6, URI: "urn:x", Direction: DirectionRecvOnly}, {ID: 7, URI: ExtRID, Direction: DirectionSendOnly}}
	got := MatchHeaderExtensions(offered, []HeaderExtension{{URI: ExtMid}, {URI: ExtRID}})
	want := []HeaderExtension{{ID: 4, URI: ExtMid}, {ID: 7, URI: ExtRID, Direction: DirectionRecvOnly}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDescriptionTransport(t *testing.T) {
	d := parseFixture(t, "chrome-131-audio-video.sdp")
	p := d.Transport()
	if p.ICEUfrag != "g/9P" || p.ICEPassword != "Pro8qlqf2Y2lLFhIqONRrLVn" || len(p.Fingerprints) != 1 || len(p.Candidates) != 2 || p.ICELite {
		t.Errorf("Transport = %+v", p)
	}
	for _, s := range d.Sections {
		s.Rejected = true
	}
	if p := d.Transport(); p.ICEUfrag != "" {
		t.Errorf("all rejected: Transport = %+v", p)
	}
}

func TestWildcardFeedback(t *testing.T) {
	l := subscriberLocal()
	l.Media = l.Media[:2]
	for i := range l.Media {
		l.Media[i].Feedback = []string{FeedbackCCFB}
	}
	sdp, err := Offer(l)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(sdp, "a=rtcp-fb:* ack ccfb\r\n"); got != len(l.Media) {
		t.Fatalf("%d wildcard lines for %d sections:\n%s", got, len(l.Media), sdp)
	}
	d, err := Parse(sdp)
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range d.Sections {
		if !reflect.DeepEqual(s.Feedback, []string{FeedbackCCFB}) {
			t.Errorf("section %d feedback %v", i, s.Feedback)
		}
		for _, c := range s.Codecs {
			if !slices.Contains(c.Feedback, FeedbackCCFB) {
				t.Errorf("payload type %d feedback %v lacks the wildcard value", c.PayloadType, c.Feedback)
			}
		}
		// A parsed section is written back without repeating the wildcard value per codec.
		l.Media[i] = s.Media
	}
	again, err := Offer(l)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(again, FeedbackCCFB); got != len(l.Media) {
		t.Errorf("%q written %d times for %d sections:\n%s", FeedbackCCFB, got, len(l.Media), again)
	}
}

func TestHasFeedback(t *testing.T) {
	codecs := []Codec{{PayloadType: 96, Feedback: []string{FeedbackNACK}}, {PayloadType: 98, Feedback: []string{FeedbackCCFB}}}
	for _, tc := range []struct {
		name string
		m    Media
		want bool
	}{
		{"none", Media{Codecs: codecs[:1]}, false},
		{"codec", Media{Codecs: codecs}, true},
		{"wildcard", Media{Codecs: codecs[:1], Feedback: []string{FeedbackCCFB}}, true},
	} {
		if got := tc.m.HasFeedback(FeedbackCCFB); got != tc.want {
			t.Errorf("%s: HasFeedback = %v, want %v", tc.name, got, tc.want)
		}
	}
}
