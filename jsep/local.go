package jsep

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"github.com/mengelbart/rtc/transport"
)

// Errors of Offer, Answer and CheckAnswer. Section-level problems are wrapped in a *SectionError.
var (
	// ErrInvalidLocal reports a Local description that cannot be written.
	ErrInvalidLocal = errors.New("invalid local description")
	// ErrIncompatible reports an answer that does not match its offer.
	ErrIncompatible = errors.New("answer does not match the offer")
)

// Local is what the application sends and receives over one transport.
type Local struct {
	// Transport is written into every accepted m-section. Candidates go into
	// the first one, followed by a=end-of-candidates for an ICE-lite agent.
	Transport transport.Parameters
	// Media holds one entry per m-section, in m-line order. Rejected entries
	// keep their m-line with port zero and need no mid.
	Media []Media
	// SessionID and SessionVersion fill the o= line. A zero SessionID is
	// replaced by a random one. Renegotiation keeps the id and increments the version.
	SessionID      uint64
	SessionVersion uint64
}

// Offer writes an offer for l in the DTLS actpass role with all accepted
// sections in one BUNDLE group.
func Offer(l Local) (string, error) {
	if err := checkLocal(l); err != nil {
		return "", err
	}
	return write(l, SetupActPass), nil
}

// Answer writes an answer to remote in the DTLS passive role, so the local
// transport is the DTLS server. It checks that
// l is a valid answer: the same mids and kinds in the same order, compatible
// directions, and only offered payload types, header extension ids and rids.
// Answer does not apply Rules, the caller checks remote first.
func Answer(remote *Description, l Local) (string, error) {
	if err := checkLocal(l); err != nil {
		return "", err
	}
	if len(l.Media) != len(remote.Sections) {
		return "", fmt.Errorf("%w: %d m-sections, the offer has %d", ErrIncompatible, len(l.Media), len(remote.Sections))
	}
	var bundle []string
	if len(remote.Bundle) > 0 {
		bundle = remote.Bundle[0]
	}
	var errs []error
	for i, s := range remote.Sections {
		m := &l.Media[i]
		add := func(err error) { errs = append(errs, &SectionError{Index: i, Mid: m.Mid, Err: err}) }
		for _, err := range compatible(&s.Media, m) {
			add(err)
		}
		if m.Rejected {
			continue
		}
		if s.Setup != SetupActPass && s.Setup != SetupActive {
			add(fmt.Errorf("%w: offer has %q", ErrSetupRole, s.Setup))
		}
		if !slices.Contains(bundle, m.Mid) {
			add(ErrNotBundled)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return "", err
	}
	return write(l, SetupPassive), nil
}

// CheckAnswer checks that answer is a valid answer to the offer written from
// offer: the same mids and kinds in the same order, the remote side in the
// active or passive role, compatible directions, and only offered payload
// types, header extension ids and rids. It does not apply Rules. It returns
// the local DTLS role, the opposite of the remote one.
func CheckAnswer(offer Local, answer *Description) (transport.DTLSRole, error) {
	if len(offer.Media) != len(answer.Sections) {
		return 0, fmt.Errorf("%w: %d m-sections, the offer has %d", ErrIncompatible, len(answer.Sections), len(offer.Media))
	}
	var errs []error
	var remote Setup
	for i, s := range answer.Sections {
		add := func(err error) { errs = append(errs, &SectionError{Index: i, Mid: s.Mid, Err: err}) }
		for _, err := range compatible(&offer.Media[i], &s.Media) {
			add(err)
		}
		if s.Rejected {
			continue
		}
		switch {
		case s.Setup != SetupActive && s.Setup != SetupPassive:
			add(fmt.Errorf("%w: answer to an actpass offer must be active or passive, got %q", ErrSetupRole, s.Setup))
		case remote == "":
			remote = s.Setup
		case s.Setup != remote:
			add(fmt.Errorf("%w: %q differs from %q of the bundled sections", ErrSetupRole, s.Setup, remote))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return 0, err
	}
	if remote == SetupPassive {
		return transport.DTLSClient, nil
	}
	return transport.DTLSServer, nil
}

// compatible checks the answer section a against the offer section o.
func compatible(o, a *Media) []error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%w: "+format, append([]any{ErrIncompatible}, args...)...))
	}
	if a.Mid != o.Mid {
		bad("mid %q, offered %q", a.Mid, o.Mid)
	}
	if a.Kind != o.Kind {
		bad("kind %s, offered %s", a.Kind, o.Kind)
	}
	if o.Rejected && !a.Rejected {
		bad("accepts a rejected m-section")
	}
	if a.Rejected || len(errs) > 0 {
		return errs
	}
	if protocol(a) != protocol(o) {
		bad("protocol %s, offered %s", protocol(a), protocol(o))
	}
	if !directionAllowed(direction(o), direction(a)) {
		bad("direction %s in answer to %s", direction(a), direction(o))
	}
	for _, c := range a.Codecs {
		oc, ok := o.Codec(c.PayloadType)
		if !ok || !sameCodec(oc, c) {
			bad("payload type %d %s/%d not offered", c.PayloadType, c.Name, c.ClockRate)
		}
	}
	for _, e := range a.HeaderExtensions {
		if id, ok := o.HeaderExtensionID(e.URI); !ok || id != e.ID {
			bad("header extension %d %s not offered", e.ID, e.URI)
		}
	}
	for _, r := range a.RIDs {
		if !slices.ContainsFunc(o.RIDs, func(or RID) bool { return or.ID == r.ID && or.Direction != r.Direction }) {
			bad("rid %s %s not offered in the opposite direction", r.ID, r.Direction)
		}
	}
	return errs
}

func directionAllowed(offer, answer Direction) bool {
	switch offer {
	case DirectionSendRecv:
		return true
	case DirectionSendOnly:
		return answer == DirectionRecvOnly || answer == DirectionInactive
	case DirectionRecvOnly:
		return answer == DirectionSendOnly || answer == DirectionInactive
	}
	return answer == DirectionInactive
}

func sameCodec(a, b Codec) bool {
	ch := func(c Codec) int { return max(c.Channels, 1) }
	return strings.EqualFold(a.Name, b.Name) && a.ClockRate == b.ClockRate && ch(a) == ch(b)
}

func direction(m *Media) Direction {
	if m.Direction == "" {
		return DirectionSendRecv
	}
	return m.Direction
}

func protocol(m *Media) string {
	switch {
	case m.Protocol != "":
		return m.Protocol
	case m.Kind == KindApplication:
		return ProtocolSCTP
	}
	return ProtocolRTP
}

// checkLocal checks what Offer and Answer need to write valid SDP.
func checkLocal(l Local) error {
	var errs []error
	if l.Transport.ICEUfrag == "" || l.Transport.ICEPassword == "" {
		errs = append(errs, fmt.Errorf("%w: %w", ErrInvalidLocal, ErrNoICECredentials))
	}
	if len(l.Transport.Fingerprints) == 0 {
		errs = append(errs, fmt.Errorf("%w: %w", ErrInvalidLocal, ErrNoFingerprint))
	}
	accepted := 0
	mids := make(map[string]bool)
	extIDs := make(map[string]int)
	for i := range l.Media {
		m := &l.Media[i]
		add := func(err error) {
			errs = append(errs, &SectionError{Index: i, Mid: m.Mid, Err: fmt.Errorf("%w: %w", ErrInvalidLocal, err)})
		}
		switch {
		case m.Mid == "" && !m.Rejected:
			add(ErrNoMid)
		case m.Mid != "" && mids[m.Mid]:
			add(ErrDuplicateMid)
		}
		mids[m.Mid] = true
		if !m.Rejected {
			accepted++
		}
		switch m.Kind {
		case KindAudio, KindVideo:
			if m.Rejected {
				continue
			}
			if len(m.Codecs) == 0 {
				add(errors.New("no codecs"))
			}
			for _, err := range checkCodecs(m.Codecs) {
				add(err)
			}
			for _, e := range m.HeaderExtensions {
				if e.ID < 1 || e.ID > 255 || e.ID == 15 {
					add(fmt.Errorf("header extension id %d out of range", e.ID))
				}
				if id, ok := extIDs[e.URI]; ok && id != e.ID {
					add(fmt.Errorf("header extension %s has id %d and %d in one BUNDLE group", e.URI, id, e.ID))
				}
				extIDs[e.URI] = e.ID
			}
			if err := checkSimulcast(m); err != nil {
				add(err)
			}
		case KindApplication:
		default:
			add(fmt.Errorf("%w: %s", ErrUnsupportedKind, m.Kind))
		}
	}
	if accepted == 0 {
		errs = append(errs, fmt.Errorf("%w: no accepted m-section", ErrInvalidLocal))
	}
	return errors.Join(errs...)
}

func checkCodecs(codecs []Codec) []error {
	var errs []error
	pts := make(map[uint8]bool)
	for _, c := range codecs {
		if c.PayloadType > 127 {
			errs = append(errs, fmt.Errorf("payload type %d out of range", c.PayloadType))
		}
		if err := checkMuxPayloadType(c.PayloadType); err != nil {
			errs = append(errs, err)
		}
		if pts[c.PayloadType] {
			errs = append(errs, fmt.Errorf("duplicate payload type %d", c.PayloadType))
		}
		pts[c.PayloadType] = true
		if c.Name == "" || c.ClockRate == 0 {
			errs = append(errs, fmt.Errorf("payload type %d without name or clock rate", c.PayloadType))
		}
	}
	for _, c := range codecs {
		if apt, ok := APT(c); ok && !pts[apt] {
			errs = append(errs, fmt.Errorf("payload type %d repairs unknown payload type %d", c.PayloadType, apt))
		}
	}
	return errs
}

// APT returns the associated payload type of an rtx codec.
func APT(c Codec) (uint8, bool) {
	if !strings.EqualFold(c.Name, "rtx") {
		return 0, false
	}
	v, ok := fmtpParam(c.Fmtp, "apt")
	if !ok {
		return 0, false
	}
	pt, err := strconv.ParseUint(v, 10, 7)
	return uint8(pt), err == nil
}

// fmtpParam returns the value of key in a "k=v;k=v" fmtp string.
func fmtpParam(fmtp, key string) (string, bool) {
	for p := range strings.SplitSeq(fmtp, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

// sdpWriter writes CRLF-terminated lines.
type sdpWriter struct{ strings.Builder }

func (w *sdpWriter) line(format string, args ...any) {
	fmt.Fprintf(w, format, args...)
	w.WriteString("\r\n")
}

func write(l Local, setup Setup) string {
	var bundle []string
	mixed := false
	for _, m := range l.Media {
		if !m.Rejected {
			bundle = append(bundle, m.Mid)
		}
		for _, e := range m.HeaderExtensions {
			mixed = mixed || e.ID > 14
		}
	}
	id := l.SessionID
	if id == 0 {
		id = rand.Uint64() >> 1
	}

	var w sdpWriter
	w.line("v=0")
	w.line("o=- %d %d IN IP4 0.0.0.0", id, l.SessionVersion)
	w.line("s=-")
	w.line("t=0 0")
	w.line("a=group:BUNDLE %s", strings.Join(bundle, " "))
	if mixed {
		w.line("a=extmap-allow-mixed")
	}
	if l.Transport.ICELite {
		w.line("a=ice-lite")
	}
	for i := range l.Media {
		m := &l.Media[i]
		if m.Rejected {
			w.rejected(m)
			continue
		}
		w.mLine(m, 9)
		w.line("a=mid:%s", m.Mid)
		w.transport(l.Transport, setup, m.Mid == bundle[0])
		if m.Kind == KindApplication {
			w.sctp(m)
		} else {
			w.rtp(m)
		}
	}
	return w.String()
}

func (w *sdpWriter) mLine(m *Media, port int) {
	var formats []string
	if m.Kind == KindApplication {
		formats = []string{"webrtc-datachannel"}
	}
	for _, c := range m.Codecs {
		formats = append(formats, strconv.Itoa(int(c.PayloadType)))
	}
	if len(formats) == 0 {
		formats = []string{"0"}
	}
	w.line("m=%s %d %s %s", m.Kind, port, protocol(m), strings.Join(formats, " "))
	w.line("c=IN IP4 0.0.0.0")
}

func (w *sdpWriter) rejected(m *Media) {
	w.mLine(m, 0)
	if m.Mid != "" {
		w.line("a=mid:%s", m.Mid)
	}
	w.line("a=inactive")
}

func (w *sdpWriter) transport(p transport.Parameters, setup Setup, candidates bool) {
	w.line("a=ice-ufrag:%s", p.ICEUfrag)
	w.line("a=ice-pwd:%s", p.ICEPassword)
	for _, fp := range p.Fingerprints {
		w.line("a=fingerprint:%s", fp)
	}
	w.line("a=setup:%s", setup)
	if !candidates {
		return
	}
	for _, c := range p.Candidates {
		w.line("a=candidate:%s", c)
	}
	if p.ICELite {
		w.line("a=end-of-candidates")
	}
}

func (w *sdpWriter) sctp(m *Media) {
	port := m.SCTPPort
	if port == 0 {
		port = 5000
	}
	w.line("a=sctp-port:%d", port)
	if m.MaxMessageSize > 0 {
		w.line("a=max-message-size:%d", m.MaxMessageSize)
	}
}

func (w *sdpWriter) rtp(m *Media) {
	w.line("a=rtcp-mux")
	if m.RTCPRsize {
		w.line("a=rtcp-rsize")
	}
	w.line("a=%s", direction(m))
	if len(m.MSID) > 0 {
		w.line("a=msid:%s", strings.Join(m.MSID, " "))
	}
	for _, e := range m.HeaderExtensions {
		if e.Direction != "" {
			w.line("a=extmap:%d/%s %s", e.ID, e.Direction, e.URI)
		} else {
			w.line("a=extmap:%d %s", e.ID, e.URI)
		}
	}
	for _, c := range m.Codecs {
		rtpmap := fmt.Sprintf("%s/%d", c.Name, c.ClockRate)
		if c.Channels > 0 {
			rtpmap += fmt.Sprintf("/%d", c.Channels)
		}
		w.line("a=rtpmap:%d %s", c.PayloadType, rtpmap)
		if c.Fmtp != "" {
			w.line("a=fmtp:%d %s", c.PayloadType, c.Fmtp)
		}
		for _, fb := range c.Feedback {
			if !slices.Contains(m.Feedback, fb) {
				w.line("a=rtcp-fb:%d %s", c.PayloadType, fb)
			}
		}
	}
	for _, fb := range m.Feedback {
		w.line("a=rtcp-fb:* %s", fb)
	}
	for _, r := range m.RIDs {
		if r.Params != "" {
			w.line("a=rid:%s %s %s", r.ID, r.Direction, r.Params)
		} else {
			w.line("a=rid:%s %s", r.ID, r.Direction)
		}
	}
	if s := m.Simulcast; s != nil {
		var parts []string
		if len(s.Send) > 0 {
			parts = append(parts, "send "+simulcastList(s.Send))
		}
		if len(s.Recv) > 0 {
			parts = append(parts, "recv "+simulcastList(s.Recv))
		}
		if len(parts) > 0 {
			w.line("a=simulcast:%s", strings.Join(parts, " "))
		}
	}
	for _, g := range m.SSRCGroups {
		ids := make([]string, len(g.SSRCs))
		for i, s := range g.SSRCs {
			ids[i] = strconv.FormatUint(uint64(s), 10)
		}
		w.line("a=ssrc-group:%s %s", g.Semantics, strings.Join(ids, " "))
	}
	for _, s := range m.SSRCs {
		if s.CNAME != "" {
			w.line("a=ssrc:%d cname:%s", s.SSRC, s.CNAME)
		}
		if s.MSID != "" {
			w.line("a=ssrc:%d msid:%s", s.SSRC, s.MSID)
		}
		if s.CNAME == "" && s.MSID == "" {
			w.line("a=ssrc:%d", s.SSRC)
		}
	}
}

func simulcastList(streams [][]SimulcastStream) string {
	alts := make([]string, len(streams))
	for i, stream := range streams {
		ids := make([]string, len(stream))
		for j, s := range stream {
			ids[j] = s.RID
			if s.Paused {
				ids[j] = "~" + s.RID
			}
		}
		alts[i] = strings.Join(ids, ",")
	}
	return strings.Join(alts, ";")
}
