package jsep

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const fixtures = "../testdata/sdp"

// invalidFixtures maps each file in testdata/sdp/invalid to the errors DefaultRules or Answer must report.
var invalidFixtures = map[string][]error{
	"bundle-incomplete.sdp": {ErrNotBundled},
	"no-bundle.sdp":         {ErrNoBundle},
	"no-fingerprint.sdp":    {ErrNoFingerprint},
	"no-rtcp-mux.sdp":       {ErrNoRTCPMux},
	"passive-setup.sdp":     {ErrSetupRole},
	"plan-b.sdp":            {ErrPlanB},
	"rtp-avp.sdp":           {ErrUnsupportedProtocol},
	"ssrc-simulcast.sdp":    {ErrSSRCSimulcast},
}

func readFixture(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func glob(t *testing.T, pattern string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(fixtures, pattern))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no fixtures match %s", pattern)
	}
	return files
}

func TestValidFixtures(t *testing.T) {
	for _, path := range glob(t, "*.sdp") {
		raw := readFixture(t, path)
		for _, variant := range []struct {
			name string
			raw  string
		}{
			{"crlf", raw},
			{"lf", strings.ReplaceAll(raw, "\r\n", "\n")},
		} {
			t.Run(filepath.Base(path)+"/"+variant.name, func(t *testing.T) {
				d, err := Parse(variant.raw)
				if err != nil {
					t.Fatalf("Parse: %v", err)
				}
				if err := DefaultRules.Check(d); err != nil {
					t.Fatalf("Check: %v", err)
				}
				for _, m := range d.Sections {
					if m.Kind == KindApplication {
						continue
					}
					if len(m.Codecs) == 0 {
						t.Errorf("mid %s: no codecs", m.Mid)
					}
					for _, c := range m.Codecs {
						if c.Name == "" || c.ClockRate == 0 {
							t.Errorf("mid %s: payload type %d without rtpmap", m.Mid, c.PayloadType)
						}
					}
					// Sections that signal their SSRCs (pion) may omit the mid extension.
					if _, ok := m.HeaderExtensionID(ExtMid); !ok && len(m.SSRCs) == 0 {
						t.Errorf("mid %s: no mid header extension", m.Mid)
					}
				}
			})
		}
	}
}

func TestInvalidFixtures(t *testing.T) {
	for _, path := range glob(t, "invalid/*.sdp") {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			want, ok := invalidFixtures[name]
			if !ok {
				t.Fatalf("no expected errors listed for %s", name)
			}
			d, err := Parse(readFixture(t, path))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			err = DefaultRules.Check(d)
			if err == nil {
				_, err = Answer(d, answerLocal(d))
			}
			if err == nil {
				t.Fatal("Check and Answer succeeded")
			}
			for _, w := range want {
				if !errors.Is(err, w) {
					t.Errorf("error %q does not wrap %q", err, w)
				}
			}
		})
	}
}

func parseFixture(t *testing.T, name string) *Description {
	t.Helper()
	d, err := Parse(readFixture(t, filepath.Join(fixtures, name)))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func sectionByMid(t *testing.T, d *Description, mid string) *Section {
	t.Helper()
	m, ok := d.Section(mid)
	if !ok {
		t.Fatalf("no m-section with mid %q", mid)
	}
	return m
}

func TestChromeAudioVideo(t *testing.T) {
	d := parseFixture(t, "chrome-131-audio-video.sdp")
	if want := [][]string{{"0", "1"}}; !reflect.DeepEqual(d.Bundle, want) {
		t.Errorf("Bundle = %v, want %v", d.Bundle, want)
	}
	if !d.ExtmapAllowMixed {
		t.Error("ExtmapAllowMixed not set")
	}

	audio := sectionByMid(t, d, "0")
	if audio.Kind != KindAudio || audio.Direction != DirectionSendRecv || !audio.RTCPMux {
		t.Errorf("audio = %s %s mux=%v", audio.Kind, audio.Direction, audio.RTCPMux)
	}
	if audio.ICE.Ufrag != "g/9P" || audio.ICE.Pwd != "Pro8qlqf2Y2lLFhIqONRrLVn" {
		t.Errorf("ICE = %+v", audio.ICE)
	}
	if audio.Setup != SetupActPass {
		t.Errorf("Setup = %s", audio.Setup)
	}
	if len(audio.Fingerprints) != 1 || audio.Fingerprints[0].Algorithm != "sha-256" {
		t.Errorf("Fingerprints = %v", audio.Fingerprints)
	}
	if len(audio.Candidates) != 2 {
		t.Errorf("Candidates = %d, want 2", len(audio.Candidates))
	}
	opus, ok := audio.Codec(111)
	want := Codec{PayloadType: 111, Name: "opus", ClockRate: 48000, Channels: 2, Fmtp: "minptime=10;useinbandfec=1", Feedback: []string{"transport-cc"}}
	if !ok || !reflect.DeepEqual(opus, want) {
		t.Errorf("opus = %+v, want %+v", opus, want)
	}
	if id, _ := audio.HeaderExtensionID(ExtTransportCC); id != 3 {
		t.Errorf("transport-cc id = %d, want 3", id)
	}

	video := sectionByMid(t, d, "1")
	if video.Kind != KindVideo || !video.RTCPRsize {
		t.Errorf("video = %s rsize=%v", video.Kind, video.RTCPRsize)
	}
	vp8, _ := video.Codec(96)
	if vp8.Name != "VP8" || !reflect.DeepEqual(vp8.Feedback, []string{"goog-remb", "transport-cc", "ccm fir", "nack", "nack pli"}) {
		t.Errorf("VP8 = %+v", vp8)
	}
	if rtx, _ := video.Codec(97); rtx.Name != "rtx" || rtx.Fmtp != "apt=96" {
		t.Errorf("rtx = %+v", rtx)
	}
	if av1, _ := video.Codec(45); av1.Name != "AV1" {
		t.Errorf("AV1 = %+v", av1)
	}
	if want := []SSRCGroup{{Semantics: "FID", SSRCs: []uint32{2231688683, 4252156713}}}; !reflect.DeepEqual(video.SSRCGroups, want) {
		t.Errorf("SSRCGroups = %v, want %v", video.SSRCGroups, want)
	}
	if len(video.SSRCs) != 2 || video.SSRCs[0].CNAME != "q5Ty8bGd0qPgMSWF" {
		t.Errorf("SSRCs = %+v", video.SSRCs)
	}
	if video.Simulcast != nil || len(video.RIDs) != 0 {
		t.Error("unexpected simulcast")
	}
}

func TestChromeSimulcast(t *testing.T) {
	d := parseFixture(t, "chrome-131-simulcast.sdp")
	video := sectionByMid(t, d, "1")
	if video.Direction != DirectionSendOnly {
		t.Errorf("Direction = %s", video.Direction)
	}
	wantRIDs := []RID{{ID: "q", Direction: "send"}, {ID: "h", Direction: "send"}, {ID: "f", Direction: "send"}}
	if !reflect.DeepEqual(video.RIDs, wantRIDs) {
		t.Errorf("RIDs = %v, want %v", video.RIDs, wantRIDs)
	}
	wantSim := &Simulcast{Send: [][]SimulcastStream{{{RID: "q"}}, {{RID: "h"}}, {{RID: "f"}}}}
	if !reflect.DeepEqual(video.Simulcast, wantSim) {
		t.Errorf("Simulcast = %+v, want %+v", video.Simulcast, wantSim)
	}
	if len(video.SSRCs) != 0 {
		t.Errorf("SSRCs = %v, want none", video.SSRCs)
	}
	for uri, want := range map[string]int{ExtMid: 4, ExtRID: 10, ExtRepairedRID: 11} {
		if id, _ := video.HeaderExtensionID(uri); id != want {
			t.Errorf("%s id = %d, want %d", uri, id, want)
		}
	}
}

func TestFirefoxSessionLevelTransport(t *testing.T) {
	d := parseFixture(t, "firefox-133-audio-video.sdp")
	for _, m := range d.Sections {
		if len(m.Fingerprints) != 1 || m.Fingerprints[0].Value[:2] != "56" {
			t.Errorf("mid %s: Fingerprints = %v", m.Mid, m.Fingerprints)
		}
		if !reflect.DeepEqual(m.ICE.Options, []string{"trickle"}) {
			t.Errorf("mid %s: ICE options = %v", m.Mid, m.ICE.Options)
		}
	}
	video := sectionByMid(t, d, "1")
	want := HeaderExtension{ID: 6, URI: "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay", Direction: DirectionRecvOnly}
	if !reflect.DeepEqual(video.HeaderExtensions[3], want) {
		t.Errorf("extmap = %+v, want %+v", video.HeaderExtensions[3], want)
	}
}

func TestBundleTransportInheritance(t *testing.T) {
	const otherUfrag = "diff"
	const otherPwd = "different-password-1234"
	const base = "v=0\n" +
		"o=- 1 1 IN IP4 127.0.0.1\n" +
		"s=-\n" +
		"t=0 0\n" +
		"a=group:BUNDLE audio video\n" +
		"m=video %d UDP/TLS/RTP/SAVPF 96\n" +
		"a=mid:video\n" +
		"a=rtpmap:96 VP8/90000\n" +
		"%s" +
		"m=audio 9 UDP/TLS/RTP/SAVPF 111\n" +
		"a=mid:audio\n" +
		"a=rtpmap:111 opus/48000/2\n" +
		"a=ice-ufrag:bund\n" +
		"a=ice-pwd:bundle-password-123456\n" +
		"a=fingerprint:sha-256 AA:BB\n" +
		"a=setup:%s\n" +
		"a=rtcp-mux\n" +
		"a=rtcp-rsize\n"
	for _, tc := range []struct {
		name       string
		videoPort  int
		videoAttrs string
		setup      Setup
		wantErr    error
	}{
		{name: "answer", videoPort: 9, setup: SetupActive},
		{name: "bundle-only offer", videoAttrs: "a=bundle-only\n", setup: SetupActPass},
		{name: "offer without negotiation history", videoPort: 9, setup: SetupActPass},
		{
			name:       "conflicting ICE credentials",
			videoPort:  9,
			videoAttrs: "a=ice-ufrag:" + otherUfrag + "\na=ice-pwd:" + otherPwd + "\n",
			setup:      SetupActive,
			wantErr:    ErrTransportMismatch,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Parse(fmt.Sprintf(base, tc.videoPort, tc.videoAttrs, tc.setup))
			if err != nil {
				t.Fatal(err)
			}
			video := sectionByMid(t, d, "video")
			if !video.RTCPRsize {
				t.Error("video did not inherit rtcp-rsize")
			}
			if err := DefaultRules.Check(d); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Check error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if video.ICE.Ufrag != otherUfrag || video.ICE.Pwd != otherPwd {
					t.Errorf("video ICE credentials = %+v, want explicitly signaled credentials", video.ICE)
				}
				return
			}
			if tc.setup == SetupActPass {
				if _, err := Answer(d, answerLocal(d)); err != nil {
					t.Fatal(err)
				}
			} else if _, err := CheckAnswer(answerLocal(d), d); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDataChannel(t *testing.T) {
	d := parseFixture(t, "chrome-131-audio-video-datachannel.sdp")
	app := sectionByMid(t, d, "2")
	if app.Kind != KindApplication || app.Protocol != "UDP/DTLS/SCTP" || app.SCTPPort != 5000 || app.MaxMessageSize != 262144 {
		t.Errorf("application = %+v", app)
	}
}

func TestParseMalformed(t *testing.T) {
	base := readFixture(t, filepath.Join(fixtures, "chrome-131-audio-video.sdp"))
	for _, tc := range []struct {
		name, old, new string
	}{
		{"rtpmap unknown pt", "a=rtpmap:111 opus/48000/2", "a=rtpmap:112 opus/48000/2"},
		{"rtpmap clock rate", "a=rtpmap:111 opus/48000/2", "a=rtpmap:111 opus/fast"},
		{"extmap id", "a=extmap:1 ", "a=extmap:x "},
		{"setup role", "a=setup:actpass", "a=setup:both"},
		{"ssrc", "a=ssrc:1006924820 cname", "a=ssrc:abc cname"},
		{"rid direction", "a=ssrc-group:FID", "a=rid:q sideways\r\na=ssrc-group:FID"},
		{"simulcast", "a=ssrc-group:FID", "a=simulcast:send\r\na=ssrc-group:FID"},
		{"not sdp", base, "hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(base, tc.old, tc.new, 1)
			if raw == base {
				t.Fatalf("replacement %q not found", tc.old)
			}
			if _, err := Parse(raw); !errors.Is(err, ErrMalformed) {
				t.Fatalf("Parse error = %v, want ErrMalformed", err)
			}
		})
	}
}

func TestDefaultRules(t *testing.T) {
	base := readFixture(t, filepath.Join(fixtures, "chrome-131-simulcast.sdp"))
	for _, tc := range []struct {
		name, old, new string
		want           error
	}{
		{"simulcast unknown rid", "a=simulcast:send q;h;f", "a=simulcast:send q;h;x", ErrSimulcast},
		{"two bundle groups", "a=group:BUNDLE 0 1", "a=group:BUNDLE 0\r\na=group:BUNDLE 1", ErrMultipleBundle},
		{"unknown bundle mid", "a=group:BUNDLE 0 1", "a=group:BUNDLE 0 1 2", ErrUnknownBundleMid},
		{"duplicate mid", "a=mid:1", "a=mid:0", ErrDuplicateMid},
		{"ice mismatch", "a=ice-ufrag:dzt0\r\na=ice-pwd:jvU85eE7dGsy2LuDG5iaN1xq\r\na=ice-options:trickle\r\na=fingerprint:sha-256 10:F4", "a=ice-ufrag:abcd\r\na=ice-pwd:jvU85eE7dGsy2LuDG5iaN1xq\r\na=ice-options:trickle\r\na=fingerprint:sha-256 10:F4", ErrTransportMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(base, tc.old, tc.new, 1)
			if raw == base {
				t.Fatalf("replacement %q not found", tc.old)
			}
			d, err := Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := DefaultRules.Check(d); !errors.Is(err, tc.want) {
				t.Fatalf("Check error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestSectionErrorUnwrap(t *testing.T) {
	d := parseFixture(t, "invalid/no-rtcp-mux.sdp")
	var se *SectionError
	if err := DefaultRules.Check(d); !errors.As(err, &se) || se.Mid != "0" {
		t.Fatalf("Check error = %v, want *SectionError for mid 0", err)
	}
}
