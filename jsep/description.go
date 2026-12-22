// Package jsep parses, checks and builds the SDP that browsers exchange in
// JSEP offer/answer (RFC 8829).
//
// It is stateless: Parse turns a remote description into a Description,
// Rules decide whether it is accepted, and Offer and Answer write SDP from a
// Local description the application fills. Signaling, offer queues and
// connection topology are left to the application.
package jsep

import (
	"slices"

	"github.com/mengelbart/rtc/transport"
)

// Kind is the media type of an m-section.
type Kind string

// Media kinds.
const (
	KindAudio       Kind = "audio"
	KindVideo       Kind = "video"
	KindApplication Kind = "application"
)

// Direction is the media direction attribute of an m-section or header extension.
type Direction string

// Directions. An m-section without a direction attribute is sendrecv.
const (
	DirectionSendRecv Direction = "sendrecv"
	DirectionSendOnly Direction = "sendonly"
	DirectionRecvOnly Direction = "recvonly"
	DirectionInactive Direction = "inactive"
)

// Setup is the DTLS role from a=setup (RFC 5763).
type Setup string

// Setup roles.
const (
	SetupActPass  Setup = "actpass"
	SetupActive   Setup = "active"
	SetupPassive  Setup = "passive"
	SetupHoldConn Setup = "holdconn"
)

// Transport protocols of m-sections.
const (
	ProtocolRTP  = "UDP/TLS/RTP/SAVPF"
	ProtocolSCTP = "UDP/DTLS/SCTP"
)

// Description is a parsed session description.
type Description struct {
	// Bundle holds the mids of each a=group:BUNDLE line, in order.
	Bundle [][]string `json:"bundle"`
	// ICELite is set by a session-level a=ice-lite.
	ICELite          bool       `json:"iceLite,omitempty"`
	ExtmapAllowMixed bool       `json:"extmapAllowMixed,omitempty"`
	Sections         []*Section `json:"sections"`
}

// Section is one parsed m-section: its media content plus the transport
// attributes, resolved against the session level and BUNDLE tag.
type Section struct {
	Media
	Port int `json:"port"`
	// BundleOnly is set by a=bundle-only. A zero port without it rejects the section.
	BundleOnly bool `json:"bundleOnly,omitempty"`
	RTCPMux    bool `json:"rtcpMux"`

	ICE          ICE                     `json:"ice"`
	Fingerprints []transport.Fingerprint `json:"fingerprints"`
	Setup        Setup                   `json:"setup"`
	Candidates   []string                `json:"candidates,omitempty"`
}

// Media is the content of one m-section. Offer and Answer take one per
// m-section in Local and add the transport attributes themselves.
type Media struct {
	Mid  string `json:"mid"`
	Kind Kind   `json:"kind"`
	// Protocol defaults to ProtocolRTP for audio and video and ProtocolSCTP
	// for application sections when empty.
	Protocol string `json:"protocol"`
	// Rejected marks a section with port zero.
	Rejected bool `json:"rejected,omitempty"`
	// Direction is empty for application sections. Offer and Answer write
	// sendrecv for an empty direction of audio and video.
	Direction Direction `json:"direction,omitempty"`
	RTCPRsize bool      `json:"rtcpRsize,omitempty"`

	// MSID holds the a=msid stream and track id.
	MSID   []string `json:"msid,omitempty"`
	Codecs []Codec  `json:"codecs,omitempty"`
	// Feedback holds the a=rtcp-fb values for all payload types, written with
	// the wildcard "*".
	Feedback         []string          `json:"feedback,omitempty"`
	HeaderExtensions []HeaderExtension `json:"headerExtensions,omitempty"`
	RIDs             []RID             `json:"rids,omitempty"`
	Simulcast        *Simulcast        `json:"simulcast,omitempty"`
	SSRCs            []SSRC            `json:"ssrcs,omitempty"`
	SSRCGroups       []SSRCGroup       `json:"ssrcGroups,omitempty"`

	SCTPPort       int `json:"sctpPort,omitempty"`
	MaxMessageSize int `json:"maxMessageSize,omitempty"`
}

// ICE holds ICE credentials and options.
type ICE struct {
	Ufrag   string   `json:"ufrag"`
	Pwd     string   `json:"pwd"`
	Options []string `json:"options,omitempty"`
}

// Codec is one payload type of an m-section, in m-line order.
type Codec struct {
	PayloadType uint8  `json:"payloadType"`
	Name        string `json:"name"`
	ClockRate   uint32 `json:"clockRate"`
	Channels    int    `json:"channels,omitempty"`
	Fmtp        string `json:"fmtp,omitempty"`
	// Feedback holds the a=rtcp-fb values for this payload type. Parse adds the
	// wildcard values, Offer and Answer skip those that Media.Feedback lists.
	Feedback []string `json:"feedback,omitempty"`
}

// HeaderExtension is an a=extmap entry.
type HeaderExtension struct {
	ID        int       `json:"id"`
	URI       string    `json:"uri"`
	Direction Direction `json:"direction,omitempty"`
}

// RID is an a=rid line (RFC 8851).
type RID struct {
	ID string `json:"id"`
	// Direction is "send" or "recv".
	Direction string `json:"direction"`
	Params    string `json:"params,omitempty"`
}

// Simulcast is the a=simulcast attribute (RFC 8853). Each entry is one stream with its alternatives.
type Simulcast struct {
	Send [][]SimulcastStream `json:"send,omitempty"`
	Recv [][]SimulcastStream `json:"recv,omitempty"`
}

// SimulcastStream is one rid in an a=simulcast list.
type SimulcastStream struct {
	RID    string `json:"rid"`
	Paused bool   `json:"paused,omitempty"`
}

// SSRC collects the a=ssrc attributes of one SSRC.
type SSRC struct {
	SSRC  uint32 `json:"ssrc"`
	CNAME string `json:"cname,omitempty"`
	// MSID is the a=ssrc msid value, "<stream id> <track id>".
	MSID string `json:"msid,omitempty"`
}

// SSRCGroup is an a=ssrc-group line.
type SSRCGroup struct {
	Semantics string   `json:"semantics"`
	SSRCs     []uint32 `json:"ssrcs"`
}

// Codec returns the codec with payload type pt.
func (m *Media) Codec(pt uint8) (Codec, bool) {
	for _, c := range m.Codecs {
		if c.PayloadType == pt {
			return c, true
		}
	}
	return Codec{}, false
}

// HasFeedback reports whether the a=rtcp-fb value fb is listed for all payload
// types or for any codec.
func (m *Media) HasFeedback(fb string) bool {
	return slices.Contains(m.Feedback, fb) ||
		slices.ContainsFunc(m.Codecs, func(c Codec) bool { return slices.Contains(c.Feedback, fb) })
}

// HeaderExtensionID returns the id negotiated for uri.
func (m *Media) HeaderExtensionID(uri string) (int, bool) {
	for _, e := range m.HeaderExtensions {
		if e.URI == uri {
			return e.ID, true
		}
	}
	return 0, false
}

// Section returns the m-section with the given mid.
func (d *Description) Section(mid string) (*Section, bool) {
	for _, s := range d.Sections {
		if s.Mid == mid {
			return s, true
		}
	}
	return nil, false
}

// Transport returns the ICE and DTLS parameters of the first accepted
// m-section of the BUNDLE group, or of the first accepted m-section if there
// is no group. It returns zero Parameters if every section is rejected.
func (d *Description) Transport() transport.Parameters {
	s := d.tagged()
	if s == nil {
		return transport.Parameters{}
	}
	return transport.Parameters{
		ICEUfrag:     s.ICE.Ufrag,
		ICEPassword:  s.ICE.Pwd,
		ICELite:      d.ICELite,
		Fingerprints: append([]transport.Fingerprint(nil), s.Fingerprints...),
		Candidates:   append([]string(nil), s.Candidates...),
	}
}

// tagged returns the section that carries the bundle transport.
func (d *Description) tagged() *Section {
	if len(d.Bundle) > 0 {
		for _, mid := range d.Bundle[0] {
			if s, ok := d.Section(mid); ok && !s.Rejected {
				return s
			}
		}
	}
	for _, s := range d.Sections {
		if !s.Rejected {
			return s
		}
	}
	return nil
}
