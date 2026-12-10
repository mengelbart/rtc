// Package sdpmodel parses SDP into the subset of fields the session layer uses and validates it
// against the restricted negotiation rules in the README.
package sdpmodel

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

// Description is a parsed session description.
type Description struct {
	// Bundle holds the mids of each a=group:BUNDLE line, in order.
	Bundle           [][]string `json:"bundle"`
	ExtmapAllowMixed bool       `json:"extmapAllowMixed,omitempty"`
	Media            []*Media   `json:"media"`
}

// Media is one m-section. Transport attributes are resolved against the session level.
type Media struct {
	Mid      string `json:"mid"`
	Kind     Kind   `json:"kind"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
	// BundleOnly is set by a=bundle-only. A zero port without it rejects the section.
	BundleOnly bool      `json:"bundleOnly,omitempty"`
	Direction  Direction `json:"direction"`
	RTCPMux    bool      `json:"rtcpMux"`
	RTCPRsize  bool      `json:"rtcpRsize,omitempty"`

	ICE          ICE           `json:"ice"`
	Fingerprints []Fingerprint `json:"fingerprints"`
	Setup        Setup         `json:"setup"`
	Candidates   []string      `json:"candidates,omitempty"`

	MSID             []string          `json:"msid,omitempty"`
	Codecs           []Codec           `json:"codecs,omitempty"`
	HeaderExtensions []HeaderExtension `json:"headerExtensions,omitempty"`
	RIDs             []RID             `json:"rids,omitempty"`
	Simulcast        *Simulcast        `json:"simulcast,omitempty"`
	SSRCs            []SSRC            `json:"ssrcs,omitempty"`
	SSRCGroups       []SSRCGroup       `json:"ssrcGroups,omitempty"`

	SCTPPort       int `json:"sctpPort,omitempty"`
	MaxMessageSize int `json:"maxMessageSize,omitempty"`
}

// Rejected reports whether the section has port zero and is not bundle-only.
func (m *Media) Rejected() bool {
	return m.Port == 0 && !m.BundleOnly
}

// ICE holds ICE credentials and options.
type ICE struct {
	Ufrag   string   `json:"ufrag"`
	Pwd     string   `json:"pwd"`
	Options []string `json:"options,omitempty"`
}

// Fingerprint is a DTLS certificate fingerprint.
type Fingerprint struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"value"`
}

// Codec is one payload type of an m-section, in m-line order.
type Codec struct {
	PayloadType uint8  `json:"payloadType"`
	Name        string `json:"name"`
	ClockRate   uint32 `json:"clockRate"`
	Channels    int    `json:"channels,omitempty"`
	Fmtp        string `json:"fmtp,omitempty"`
	// Feedback holds a=rtcp-fb values for this payload type and for the wildcard.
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
	ID        string `json:"id"`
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
	MSID  string `json:"msid,omitempty"`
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

// HeaderExtensionID returns the id negotiated for uri.
func (m *Media) HeaderExtensionID(uri string) (int, bool) {
	for _, e := range m.HeaderExtensions {
		if e.URI == uri {
			return e.ID, true
		}
	}
	return 0, false
}

// MediaByMid returns the section with the given mid.
func (d *Description) MediaByMid(mid string) (*Media, bool) {
	for _, m := range d.Media {
		if m.Mid == mid {
			return m, true
		}
	}
	return nil, false
}
