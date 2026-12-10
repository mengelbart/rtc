package sdpmodel

import (
	"errors"
	"fmt"
)

// Validation errors. Validate wraps them in a *MediaError for section-level problems.
var (
	ErrNoBundle            = errors.New("no BUNDLE group")
	ErrMultipleBundle      = errors.New("more than one BUNDLE group")
	ErrNotBundled          = errors.New("m-section not in the BUNDLE group")
	ErrUnknownBundleMid    = errors.New("BUNDLE group names an unknown mid")
	ErrNoMid               = errors.New("missing a=mid")
	ErrDuplicateMid        = errors.New("duplicate mid")
	ErrNoRTCPMux           = errors.New("missing a=rtcp-mux")
	ErrUnsupportedKind     = errors.New("unsupported media kind")
	ErrUnsupportedProtocol = errors.New("unsupported transport protocol")
	ErrNoICECredentials    = errors.New("missing ICE ufrag or pwd")
	ErrNoFingerprint       = errors.New("missing DTLS fingerprint")
	ErrSetupRole           = errors.New("setup role must be actpass or active")
	ErrTransportMismatch   = errors.New("bundled m-sections differ in ICE credentials or fingerprints")
	ErrPlanB               = errors.New("plan-b: more than one media source in one m-section")
	ErrSSRCSimulcast       = errors.New("legacy SSRC simulcast (ssrc-group SIM)")
	ErrSimulcast           = errors.New("invalid simulcast")
)

// MediaError reports a validation failure of one m-section.
type MediaError struct {
	Index int
	Mid   string
	Err   error
}

func (e *MediaError) Error() string {
	return fmt.Sprintf("m-section %d (mid %q): %v", e.Index, e.Mid, e.Err)
}

func (e *MediaError) Unwrap() error { return e.Err }

const (
	protoRTP  = "UDP/TLS/RTP/SAVPF"
	protoSCTP = "UDP/DTLS/SCTP"
)

// Validate checks the description against the restricted negotiation rules: a single BUNDLE
// group covering every active section, rtcp-mux, DTLS-SRTP transport with the client in the
// active role, unified plan and RID-based simulcast only. It returns all violations joined.
func (d *Description) Validate() error {
	var errs []error
	add := func(i int, m *Media, err error) {
		errs = append(errs, &MediaError{Index: i, Mid: m.Mid, Err: err})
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
	inBundle := make(map[string]bool, len(bundle))
	for _, mid := range bundle {
		inBundle[mid] = true
		if _, ok := d.MediaByMid(mid); !ok {
			errs = append(errs, fmt.Errorf("%w: %q", ErrUnknownBundleMid, mid))
		}
	}

	var tagged *Media
	seen := make(map[string]bool)
	for i, m := range d.Media {
		if m.Rejected() {
			continue
		}
		if m.Mid == "" {
			add(i, m, ErrNoMid)
		} else if seen[m.Mid] {
			add(i, m, ErrDuplicateMid)
		}
		seen[m.Mid] = true
		if len(d.Bundle) == 1 && !inBundle[m.Mid] {
			add(i, m, ErrNotBundled)
		}
		for _, err := range m.validate() {
			add(i, m, err)
		}
		if tagged == nil {
			tagged = m
		} else if !sameTransport(tagged, m) {
			add(i, m, ErrTransportMismatch)
		}
	}
	return errors.Join(errs...)
}

func (m *Media) validate() []error {
	var errs []error
	switch m.Kind {
	case KindAudio, KindVideo:
		if m.Protocol != protoRTP {
			errs = append(errs, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, m.Protocol))
		}
		if !m.RTCPMux {
			errs = append(errs, ErrNoRTCPMux)
		}
		errs = append(errs, m.validateSources()...)
	case KindApplication:
		if m.Protocol != protoSCTP {
			errs = append(errs, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, m.Protocol))
		}
	default:
		errs = append(errs, fmt.Errorf("%w: %s", ErrUnsupportedKind, m.Kind))
	}
	if m.ICE.Ufrag == "" || m.ICE.Pwd == "" {
		errs = append(errs, ErrNoICECredentials)
	}
	if len(m.Fingerprints) == 0 {
		errs = append(errs, ErrNoFingerprint)
	}
	if m.Setup != SetupActPass && m.Setup != SetupActive {
		errs = append(errs, fmt.Errorf("%w: got %q", ErrSetupRole, m.Setup))
	}
	return errs
}

// validateSources rejects plan-b and SSRC simulcast and checks a=simulcast against a=rid.
func (m *Media) validateSources() []error {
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

	if m.Simulcast == nil {
		return errs
	}
	rids := make(map[string]string, len(m.RIDs))
	for _, r := range m.RIDs {
		rids[r.ID] = r.Direction
	}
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
	return errs
}

func sameTransport(a, b *Media) bool {
	if a.ICE.Ufrag != b.ICE.Ufrag || a.ICE.Pwd != b.ICE.Pwd || len(a.Fingerprints) != len(b.Fingerprints) {
		return false
	}
	for i := range a.Fingerprints {
		if a.Fingerprints[i] != b.Fingerprints[i] {
			return false
		}
	}
	return true
}
