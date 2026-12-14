package jsep

import (
	"errors"
	"fmt"
	"slices"
)

// Rule violations. Section-level problems are wrapped in a *SectionError.
var (
	ErrNoBundle            = errors.New("no BUNDLE group")
	ErrMultipleBundle      = errors.New("more than one BUNDLE group")
	ErrNotBundled          = errors.New("m-section not in the BUNDLE group")
	ErrUnknownBundleMid    = errors.New("BUNDLE group names an unknown mid")
	ErrNoMid               = errors.New("missing a=mid")
	ErrDuplicateMid        = errors.New("duplicate mid")
	ErrNoRTCPMux           = errors.New("missing a=rtcp-mux")
	ErrRTCPMuxPayloadType  = errors.New("RTP payload type conflicts with rtcp-mux")
	ErrUnsupportedKind     = errors.New("unsupported media kind")
	ErrUnsupportedProtocol = errors.New("unsupported transport protocol")
	ErrNoICECredentials    = errors.New("missing ICE ufrag or pwd")
	ErrNoFingerprint       = errors.New("missing DTLS fingerprint")
	ErrSetupRole           = errors.New("invalid DTLS setup role")
	ErrTransportMismatch   = errors.New("bundled m-sections differ in ICE credentials or fingerprints")
	ErrPlanB               = errors.New("plan-b: more than one media source in one m-section")
	ErrSSRCSimulcast       = errors.New("legacy SSRC simulcast (ssrc-group SIM)")
	ErrSimulcast           = errors.New("invalid simulcast")
)

// SectionError reports a problem with one m-section.
type SectionError struct {
	Index int
	Mid   string
	Err   error
}

func (e *SectionError) Error() string {
	return fmt.Sprintf("m-section %d (mid %q): %v", e.Index, e.Mid, e.Err)
}

func (e *SectionError) Unwrap() error { return e.Err }

// Rules decide whether a remote description is accepted.
type Rules interface {
	// Check returns nil if d is accepted, or the violations joined.
	Check(d *Description) error
}

// RulesFunc adapts a function to Rules.
type RulesFunc func(d *Description) error

// Check calls f(d).
func (f RulesFunc) Check(d *Description) error { return f(d) }

// DefaultRules accepts the restricted subset browsers are expected to send to
// a DTLS passive server: a single BUNDLE group covering every accepted
// section, rtcp-mux, DTLS-SRTP or SCTP over DTLS, a DTLS role of actpass,
// active or passive, unified plan and RID-based simulcast only. Answer and
// CheckAnswer check which role fits an offer or an answer.
var DefaultRules Rules = RulesFunc(checkDefault)

func checkDefault(d *Description) error {
	var errs []error
	add := func(i int, s *Section, err error) {
		errs = append(errs, &SectionError{Index: i, Mid: s.Mid, Err: err})
	}

	var bundle []string
	switch len(d.Bundle) {
	case 0:
		errs = append(errs, ErrNoBundle)
	case 1:
		bundle = d.Bundle[0]
	default:
		errs = append(errs, ErrMultipleBundle)
	}
	for _, mid := range bundle {
		if _, ok := d.Section(mid); !ok {
			errs = append(errs, fmt.Errorf("%w: %q", ErrUnknownBundleMid, mid))
		}
	}

	var tagged *Section
	seen := make(map[string]bool)
	for i, s := range d.Sections {
		if s.Rejected {
			continue
		}
		if s.Mid == "" {
			add(i, s, ErrNoMid)
		} else if seen[s.Mid] {
			add(i, s, ErrDuplicateMid)
		}
		seen[s.Mid] = true
		if len(d.Bundle) == 1 && !slices.Contains(bundle, s.Mid) {
			add(i, s, ErrNotBundled)
		}
		for _, err := range checkSection(s) {
			add(i, s, err)
		}
		if tagged == nil {
			tagged = s
		} else if !sameTransport(tagged, s) {
			add(i, s, ErrTransportMismatch)
		}
	}
	return errors.Join(errs...)
}

func checkSection(s *Section) []error {
	var errs []error
	switch s.Kind {
	case KindAudio, KindVideo:
		if s.Protocol != ProtocolRTP {
			errs = append(errs, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, s.Protocol))
		}
		if !s.RTCPMux {
			errs = append(errs, ErrNoRTCPMux)
		} else {
			for _, c := range s.Codecs {
				if err := checkMuxPayloadType(c.PayloadType); err != nil {
					errs = append(errs, err)
				}
			}
		}
		errs = append(errs, checkSources(&s.Media)...)
	case KindApplication:
		if s.Protocol != ProtocolSCTP {
			errs = append(errs, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, s.Protocol))
		}
	default:
		errs = append(errs, fmt.Errorf("%w: %s", ErrUnsupportedKind, s.Kind))
	}
	if s.ICE.Ufrag == "" || s.ICE.Pwd == "" {
		errs = append(errs, ErrNoICECredentials)
	}
	if len(s.Fingerprints) == 0 {
		errs = append(errs, ErrNoFingerprint)
	}
	if s.Setup != SetupActPass && s.Setup != SetupActive && s.Setup != SetupPassive {
		errs = append(errs, fmt.Errorf("%w: got %q", ErrSetupRole, s.Setup))
	}
	return errs
}

// With the marker bit set, payload types 64–95 fall in the RTCP range (RFC 5761).
func checkMuxPayloadType(pt uint8) error {
	if pt >= 64 && pt <= 95 {
		return fmt.Errorf("%w: %d", ErrRTCPMuxPayloadType, pt)
	}
	return nil
}

// checkSources rejects plan-b and SSRC simulcast and checks a=simulcast against a=rid.
func checkSources(m *Media) []error {
	var errs []error
	repair := make(map[uint32]bool)
	for _, g := range m.SSRCGroups {
		switch g.Semantics {
		case "SIM":
			errs = append(errs, ErrSSRCSimulcast)
		case "FID", "FEC-FR":
			for _, s := range g.SSRCs[1:] {
				repair[s] = true
			}
		}
	}
	primary := 0
	msids := make(map[string]bool)
	for _, s := range m.SSRCs {
		if !repair[s.SSRC] {
			primary++
		}
		if s.MSID != "" {
			msids[s.MSID] = true
		}
	}
	if len(msids) > 1 || (primary > 1 && m.Simulcast == nil && len(errs) == 0) {
		errs = append(errs, ErrPlanB)
	}
	if err := checkSimulcast(m); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// checkSimulcast checks that every rid in a=simulcast has an a=rid line in the same direction.
func checkSimulcast(m *Media) error {
	if m.Simulcast == nil {
		return nil
	}
	rids := make(map[string]string, len(m.RIDs))
	for _, r := range m.RIDs {
		rids[r.ID] = r.Direction
	}
	var errs []error
	check := func(streams [][]SimulcastStream, dir string) {
		for _, alts := range streams {
			for _, s := range alts {
				if got, ok := rids[s.RID]; !ok || got != dir {
					errs = append(errs, fmt.Errorf("%w: rid %q has no a=rid:%s %s", ErrSimulcast, s.RID, s.RID, dir))
				}
			}
		}
	}
	check(m.Simulcast.Send, "send")
	check(m.Simulcast.Recv, "recv")
	return errors.Join(errs...)
}

func sameTransport(a, b *Section) bool {
	return a.ICE.Ufrag == b.ICE.Ufrag && a.ICE.Pwd == b.ICE.Pwd && slices.Equal(a.Fingerprints, b.Fingerprints)
}
