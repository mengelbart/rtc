package simulcast

import (
	"sync"

	"github.com/pion/rtp"
)

// Extensions holds the negotiated ids of the header extensions that identify a stream, see
// jsep.ExtMid, jsep.ExtRID and jsep.ExtRepairedRID. An id of 0 disables that extension.
type Extensions struct {
	MID         uint8
	RID         uint8
	RepairedRID uint8
}

// Stream identifies the RTP stream a packet belongs to.
type Stream struct {
	// MID is the mid of the m-section, empty if not known yet.
	MID string
	// RID is the simulcast layer, empty without simulcast or if not known yet.
	RID string
	// Repair marks a retransmission stream, whose RID is the repaired one.
	Repair bool
}

// Resolver maps RTP packets to their m-section and simulcast layer.
//
// SSRC bindings are learned from the mid, RID and repaired-RID header extensions and used for
// packets that no longer carry them. A Resolver is safe for concurrent use.
type Resolver struct {
	ext Extensions

	mu       sync.Mutex
	bindings map[uint32]Stream
}

// NewResolver returns a Resolver for the extension ids negotiated in the SDP.
func NewResolver(ext Extensions) *Resolver {
	return &Resolver{ext: ext, bindings: map[uint32]Stream{}}
}

// Bind sets the stream of an SSRC from outside information such as a=ssrc lines.
func (r *Resolver) Bind(ssrc uint32, s Stream) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bindings[ssrc] = s
}

// Forget removes the binding of an SSRC.
func (r *Resolver) Forget(ssrc uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.bindings, ssrc)
}

// Resolve returns the stream of the packet with header h. ok is false if neither its mid nor its
// RID is known. A mid or RID in the header extensions replaces the one bound to the SSRC, and a
// new mid also clears the bound RID.
func (r *Resolver) Resolve(h *rtp.Header) (s Stream, ok bool) {
	mid := r.extension(h, r.ext.MID)
	rid, repair := r.extension(h, r.ext.RepairedRID), true
	if rid == "" {
		rid, repair = r.extension(h, r.ext.RID), false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok = r.bindings[h.SSRC]
	if mid == "" && rid == "" {
		return s, ok
	}
	if mid != "" && mid != s.MID {
		s = Stream{MID: mid}
	}
	if rid != "" {
		s.RID, s.Repair = rid, repair
	}
	r.bindings[h.SSRC] = s
	return s, true
}

func (r *Resolver) extension(h *rtp.Header, id uint8) string {
	if id == 0 {
		return ""
	}
	return string(h.GetExtension(id))
}
