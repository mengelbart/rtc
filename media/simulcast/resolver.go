package simulcast

import (
	"sync"

	"github.com/pion/rtp"
)

// Resolver maps RTP packets to the RID of their simulcast layer.
//
// SSRC to RID bindings are learned from the RID and repaired-RID header extensions and used for
// packets that no longer carry them. A Resolver is safe for concurrent use.
type Resolver struct {
	ridID      uint8
	repairedID uint8

	mu       sync.Mutex
	bindings map[uint32]binding
}

type binding struct {
	rid    string
	repair bool
}

// NewResolver returns a Resolver for the extension ids negotiated in the SDP, see
// jsep.ExtRID and jsep.ExtRepairedRID. An id of 0 disables that extension.
func NewResolver(ridExtID, repairedRIDExtID uint8) *Resolver {
	return &Resolver{ridID: ridExtID, repairedID: repairedRIDExtID, bindings: map[uint32]binding{}}
}

// Bind sets the RID of an SSRC from outside information such as a=ssrc lines.
// repair marks SSRCs that carry retransmissions of the layer.
func (r *Resolver) Bind(ssrc uint32, rid string, repair bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bindings[ssrc] = binding{rid: rid, repair: repair}
}

// Forget removes the binding of an SSRC.
func (r *Resolver) Forget(ssrc uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.bindings, ssrc)
}

// Resolve returns the RID of the packet with header h. repair is true for packets of a
// retransmission stream, whose RID is the repaired one. ok is false if the RID is unknown.
// A RID in the header extensions replaces a previously learned binding of the SSRC.
func (r *Resolver) Resolve(h *rtp.Header) (rid string, repair, ok bool) {
	var found binding
	var has bool
	if r.repairedID != 0 {
		if v := h.GetExtension(r.repairedID); len(v) > 0 {
			found, has = binding{rid: string(v), repair: true}, true
		}
	}
	if !has && r.ridID != 0 {
		if v := h.GetExtension(r.ridID); len(v) > 0 {
			found, has = binding{rid: string(v)}, true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if has {
		r.bindings[h.SSRC] = found
		return found.rid, found.repair, true
	}
	b, ok := r.bindings[h.SSRC]
	return b.rid, b.repair, ok
}
