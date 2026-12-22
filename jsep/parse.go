package jsep

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/mengelbart/rtc/transport"
	"github.com/pion/sdp/v3"
)

// ErrMalformed is returned by Parse for SDP that does not follow the grammar.
var ErrMalformed = errors.New("malformed SDP")

// Parse parses SDP into a Description. It checks syntax only, Rules check the
// negotiation rules.
func Parse(raw string) (*Description, error) {
	var sd sdp.SessionDescription
	if err := sd.UnmarshalString(raw); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	d := &Description{}
	session := &Section{Media: Media{Direction: DirectionSendRecv}}
	for _, a := range sd.Attributes {
		switch a.Key {
		case "group":
			if sem, mids, _ := strings.Cut(a.Value, " "); sem == "BUNDLE" {
				d.Bundle = append(d.Bundle, strings.Fields(mids))
			}
		case "extmap-allow-mixed":
			d.ExtmapAllowMixed = true
		case "ice-lite":
			d.ICELite = true
		default:
			if err := parseTransportAttr(session, a); err != nil {
				return nil, err
			}
		}
	}
	for i, md := range sd.MediaDescriptions {
		m, err := parseMedia(md, session)
		if err != nil {
			return nil, fmt.Errorf("m-section %d: %w", i, err)
		}
		d.Sections = append(d.Sections, m)
	}
	resolveBundleTransport(d, sd.MediaDescriptions)
	return d, nil
}

// Fill omitted shared transport attributes from the BUNDLE tag for every
// accepted member. Parse has no negotiation history, so it also allows these
// omissions on ordinary sections in an initial offer.
func resolveBundleTransport(d *Description, media []*sdp.MediaDescription) {
	for _, group := range d.Bundle {
		if len(group) < 2 {
			continue
		}
		tag, ok := d.Section(group[0])
		if !ok || tag.Rejected || tag.BundleOnly {
			continue
		}
		for i, m := range d.Sections {
			if m == tag || m.Rejected || !slices.Contains(group[1:], m.Mid) {
				continue
			}
			// Keep explicitly signaled attributes so validation can detect
			// inconsistencies. The tag already includes session defaults.
			md := media[i]
			if _, present := md.Attribute("ice-ufrag"); !present {
				m.ICE.Ufrag = tag.ICE.Ufrag
			}
			if _, present := md.Attribute("ice-pwd"); !present {
				m.ICE.Pwd = tag.ICE.Pwd
			}
			if _, present := md.Attribute("ice-options"); !present {
				m.ICE.Options = slices.Clone(tag.ICE.Options)
			}
			if _, present := md.Attribute("fingerprint"); !present {
				m.Fingerprints = slices.Clone(tag.Fingerprints)
			}
			if _, present := md.Attribute("setup"); !present {
				m.Setup = tag.Setup
			}
			if m.Kind == KindAudio || m.Kind == KindVideo {
				m.RTCPMux = m.RTCPMux || tag.RTCPMux
				m.RTCPRsize = m.RTCPRsize || tag.RTCPRsize
			}
		}
	}
}

func parseMedia(md *sdp.MediaDescription, session *Section) (*Section, error) {
	m := &Section{
		Media: Media{
			Kind:      Kind(md.MediaName.Media),
			Protocol:  strings.Join(md.MediaName.Protos, "/"),
			Direction: session.Direction,
		},
		Port:  md.MediaName.Port.Value,
		ICE:   session.ICE,
		Setup: session.Setup,
	}
	m.ICE.Options = append([]string(nil), session.ICE.Options...)
	m.Fingerprints = append([]transport.Fingerprint(nil), session.Fingerprints...)

	isRTP := m.Kind == KindAudio || m.Kind == KindVideo
	if isRTP {
		for _, f := range md.MediaName.Formats {
			pt, err := parsePayloadType(f)
			if err != nil {
				return nil, err
			}
			m.Codecs = append(m.Codecs, Codec{PayloadType: pt})
		}
	}

	var mediaFingerprints []transport.Fingerprint
	var wildcardFB []string
	for _, a := range md.Attributes {
		var err error
		switch a.Key {
		case "mid":
			m.Mid = a.Value
		case "bundle-only":
			m.BundleOnly = true
		case "sendrecv", "sendonly", "recvonly", "inactive":
			m.Direction = Direction(a.Key)
		case "rtcp-mux":
			m.RTCPMux = true
		case "rtcp-rsize":
			m.RTCPRsize = true
		case "msid":
			m.MSID = strings.Fields(a.Value)
		case "candidate":
			m.Candidates = append(m.Candidates, a.Value)
		case "fingerprint":
			var fp transport.Fingerprint
			fp, err = parseFingerprint(a.Value)
			mediaFingerprints = append(mediaFingerprints, fp)
		case "rtpmap":
			err = parseRTPMap(m, a.Value)
		case "fmtp":
			err = parseFmtp(m, a.Value)
		case "rtcp-fb":
			var fb []string
			fb, err = parseRTCPFB(m, a.Value)
			wildcardFB = append(wildcardFB, fb...)
		case "extmap":
			var e HeaderExtension
			e, err = parseExtmap(a.Value)
			m.HeaderExtensions = append(m.HeaderExtensions, e)
		case "rid":
			var r RID
			r, err = parseRID(a.Value)
			m.RIDs = append(m.RIDs, r)
		case "simulcast":
			m.Simulcast, err = parseSimulcast(a.Value)
		case "ssrc":
			err = parseSSRC(m, a.Value)
		case "ssrc-group":
			var g SSRCGroup
			g, err = parseSSRCGroup(a.Value)
			m.SSRCGroups = append(m.SSRCGroups, g)
		case "sctp-port":
			m.SCTPPort, err = parseIntAttr(a)
		case "max-message-size":
			m.MaxMessageSize, err = parseIntAttr(a)
		default:
			err = parseTransportAttr(m, a)
		}
		if err != nil {
			return nil, err
		}
	}
	if mediaFingerprints != nil {
		m.Fingerprints = mediaFingerprints
	}
	m.Feedback = wildcardFB
	for i := range m.Codecs {
		m.Codecs[i].Feedback = append(m.Codecs[i].Feedback, wildcardFB...)
	}
	m.Rejected = m.Port == 0 && !m.BundleOnly
	if m.Kind == KindApplication {
		m.Direction = ""
	}
	return m, nil
}

// parseTransportAttr handles attributes valid at session and media level.
func parseTransportAttr(m *Section, a sdp.Attribute) error {
	switch a.Key {
	case "ice-ufrag":
		m.ICE.Ufrag = a.Value
	case "ice-pwd":
		m.ICE.Pwd = a.Value
	case "ice-options":
		m.ICE.Options = strings.Fields(a.Value)
	case "setup":
		s := Setup(a.Value)
		switch s {
		case SetupActPass, SetupActive, SetupPassive, SetupHoldConn:
			m.Setup = s
		default:
			return malformed(a, "unknown role")
		}
	case "fingerprint":
		fp, err := parseFingerprint(a.Value)
		if err != nil {
			return err
		}
		m.Fingerprints = append(m.Fingerprints, fp)
	case "sendrecv", "sendonly", "recvonly", "inactive":
		m.Direction = Direction(a.Key)
	}
	return nil
}

func malformed(a sdp.Attribute, reason string) error {
	return fmt.Errorf("%w: a=%s:%s: %s", ErrMalformed, a.Key, a.Value, reason)
}

func parsePayloadType(s string) (uint8, error) {
	pt, err := strconv.ParseUint(s, 10, 7)
	if err != nil {
		return 0, fmt.Errorf("%w: payload type %q", ErrMalformed, s)
	}
	return uint8(pt), nil
}

// ptAndRest splits "<pt> <rest>" and returns the codec entry for pt.
func ptAndRest(m *Section, a sdp.Attribute) (*Codec, string, error) {
	f, rest, _ := strings.Cut(a.Value, " ")
	pt, err := parsePayloadType(f)
	if err != nil {
		return nil, "", malformed(a, "bad payload type")
	}
	for i := range m.Codecs {
		if m.Codecs[i].PayloadType == pt {
			return &m.Codecs[i], strings.TrimSpace(rest), nil
		}
	}
	return nil, "", malformed(a, "payload type not on the m-line")
}

func parseRTPMap(m *Section, v string) error {
	a := sdp.Attribute{Key: "rtpmap", Value: v}
	c, rest, err := ptAndRest(m, a)
	if err != nil {
		return err
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" {
		return malformed(a, "want <name>/<clock rate>[/<channels>]")
	}
	rate, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return malformed(a, "bad clock rate")
	}
	c.Name = parts[0]
	c.ClockRate = uint32(rate)
	if len(parts) == 3 {
		if c.Channels, err = strconv.Atoi(parts[2]); err != nil {
			return malformed(a, "bad channel count")
		}
	}
	return nil
}

func parseFmtp(m *Section, v string) error {
	c, rest, err := ptAndRest(m, sdp.Attribute{Key: "fmtp", Value: v})
	if err != nil {
		return err
	}
	c.Fmtp = rest
	return nil
}

// parseRTCPFB attaches feedback to its codec and returns wildcard feedback.
func parseRTCPFB(m *Section, v string) ([]string, error) {
	if pt, rest, ok := strings.Cut(v, " "); ok && pt == "*" {
		return []string{strings.TrimSpace(rest)}, nil
	}
	c, rest, err := ptAndRest(m, sdp.Attribute{Key: "rtcp-fb", Value: v})
	if err != nil {
		return nil, err
	}
	c.Feedback = append(c.Feedback, rest)
	return nil, nil
}

func parseFingerprint(v string) (transport.Fingerprint, error) {
	alg, val, ok := strings.Cut(v, " ")
	if !ok || alg == "" || val == "" {
		return transport.Fingerprint{}, malformed(sdp.Attribute{Key: "fingerprint", Value: v}, "want <algorithm> <value>")
	}
	return transport.Fingerprint{Algorithm: strings.ToLower(alg), Value: strings.TrimSpace(val)}, nil
}

func parseExtmap(v string) (HeaderExtension, error) {
	a := sdp.Attribute{Key: "extmap", Value: v}
	fields := strings.Fields(v)
	if len(fields) < 2 {
		return HeaderExtension{}, malformed(a, "want <id>[/<direction>] <uri>")
	}
	idStr, dir, _ := strings.Cut(fields[0], "/")
	id, err := strconv.Atoi(idStr)
	if err != nil || id < 1 || id > 255 {
		return HeaderExtension{}, malformed(a, "bad id")
	}
	e := HeaderExtension{ID: id, URI: fields[1], Direction: Direction(dir)}
	switch e.Direction {
	case "", DirectionSendRecv, DirectionSendOnly, DirectionRecvOnly, DirectionInactive:
	default:
		return HeaderExtension{}, malformed(a, "bad direction")
	}
	return e, nil
}

func parseRID(v string) (RID, error) {
	fields := strings.Fields(v)
	if len(fields) < 2 || (fields[1] != "send" && fields[1] != "recv") {
		return RID{}, malformed(sdp.Attribute{Key: "rid", Value: v}, "want <id> send|recv [<params>]")
	}
	return RID{ID: fields[0], Direction: fields[1], Params: strings.Join(fields[2:], " ")}, nil
}

func parseSimulcast(v string) (*Simulcast, error) {
	a := sdp.Attribute{Key: "simulcast", Value: v}
	fields := strings.Fields(v)
	if len(fields) != 2 && len(fields) != 4 {
		return nil, malformed(a, "want send|recv <list> [send|recv <list>]")
	}
	s := &Simulcast{}
	for i := 0; i < len(fields); i += 2 {
		var streams [][]SimulcastStream
		for _, alt := range strings.Split(fields[i+1], ";") {
			var stream []SimulcastStream
			for _, rid := range strings.Split(alt, ",") {
				paused := strings.HasPrefix(rid, "~")
				rid = strings.TrimPrefix(rid, "~")
				if rid == "" {
					return nil, malformed(a, "empty rid")
				}
				stream = append(stream, SimulcastStream{RID: rid, Paused: paused})
			}
			streams = append(streams, stream)
		}
		switch {
		case fields[i] == "send" && s.Send == nil:
			s.Send = streams
		case fields[i] == "recv" && s.Recv == nil:
			s.Recv = streams
		default:
			return nil, malformed(a, "bad direction")
		}
	}
	return s, nil
}

func parseSSRC(m *Section, v string) error {
	a := sdp.Attribute{Key: "ssrc", Value: v}
	idStr, attr, _ := strings.Cut(v, " ")
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		return malformed(a, "bad ssrc")
	}
	var s *SSRC
	for i := range m.SSRCs {
		if m.SSRCs[i].SSRC == uint32(id) {
			s = &m.SSRCs[i]
		}
	}
	if s == nil {
		m.SSRCs = append(m.SSRCs, SSRC{SSRC: uint32(id)})
		s = &m.SSRCs[len(m.SSRCs)-1]
	}
	key, val, _ := strings.Cut(attr, ":")
	switch key {
	case "cname":
		s.CNAME = val
	case "msid":
		s.MSID = val
	}
	return nil
}

func parseSSRCGroup(v string) (SSRCGroup, error) {
	fields := strings.Fields(v)
	if len(fields) < 2 {
		return SSRCGroup{}, malformed(sdp.Attribute{Key: "ssrc-group", Value: v}, "want <semantics> <ssrc>...")
	}
	g := SSRCGroup{Semantics: fields[0]}
	for _, f := range fields[1:] {
		id, err := strconv.ParseUint(f, 10, 32)
		if err != nil {
			return SSRCGroup{}, malformed(sdp.Attribute{Key: "ssrc-group", Value: v}, "bad ssrc")
		}
		g.SSRCs = append(g.SSRCs, uint32(id))
	}
	return g, nil
}

func parseIntAttr(a sdp.Attribute) (int, error) {
	n, err := strconv.Atoi(a.Value)
	if err != nil {
		return 0, malformed(a, "not an integer")
	}
	return n, nil
}
