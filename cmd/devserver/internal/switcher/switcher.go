// Package switcher selects one simulcast layer per subscriber of the reference SFU and switches on keyframes.
package switcher

import (
	"time"

	"github.com/mengelbart/webrtc-go/media/simulcast"
	"github.com/pion/rtp"
)

// RateSource provides the bitrate of a layer in bit/s, 0 if the layer is not active. *simulcast.Rates implements it.
type RateSource interface {
	Bitrate(rid string, now time.Time) uint64
}

// Result is the decision for one packet.
type Result struct {
	// Forward is true if the packet belongs to the selected layer.
	Forward bool
	// SSRC is the source SSRC of the selected layer, valid if Forward is true.
	// A rewriter maps it onto the subscriber's output stream.
	SSRC uint32
	// Switched is true on the first forwarded packet after a layer change, a keyframe.
	Switched bool
}

// Switcher selects one simulcast layer for one subscriber and changes layers only at a keyframe
// of the target layer. It is not safe for concurrent use.
type Switcher struct {
	codec  simulcast.Codec
	rids   []string
	target int
	cur    int
	ssrcs  []uint32
	seen   []bool
}

// New returns a Switcher over rids ordered from lowest to highest quality.
// The target starts at the lowest layer and nothing is forwarded until its keyframe arrives.
func New(codec simulcast.Codec, rids []string) *Switcher {
	return &Switcher{
		codec: codec,
		rids:  append([]string(nil), rids...),
		cur:   -1,
		ssrcs: make([]uint32, len(rids)),
		seen:  make([]bool, len(rids)),
	}
}

// SetTarget selects the layer to switch to. It returns false for an unknown RID.
func (s *Switcher) SetTarget(rid string) bool {
	i := s.index(rid)
	if i < 0 {
		return false
	}
	s.target = i
	return true
}

// SetTargetBitrate selects the highest layer whose bitrate fits into budget (bit/s). Layers
// without observed traffic are skipped, the lowest layer is the fallback. It returns the new target.
func (s *Switcher) SetTargetBitrate(budget uint64, rates RateSource, now time.Time) string {
	t := 0
	for i, rid := range s.rids {
		if r := rates.Bitrate(rid, now); r > 0 && r <= budget {
			t = i
		}
	}
	s.target = t
	return s.rids[t]
}

// Target returns the RID the switcher is moving to.
func (s *Switcher) Target() string { return s.rids[s.target] }

// Current returns the RID being forwarded, or false before the first switch.
func (s *Switcher) Current() (string, bool) {
	if s.cur < 0 {
		return "", false
	}
	return s.rids[s.cur], true
}

// KeyframeNeeded reports that a switch is pending and returns the SSRC of the target layer, which
// needs a keyframe. It is false while the target layer has not been seen. It stays true
// until the keyframe arrives, so callers rate-limit their requests.
func (s *Switcher) KeyframeNeeded() (ssrc uint32, ok bool) {
	if s.cur == s.target || !s.seen[s.target] {
		return 0, false
	}
	return s.ssrcs[s.target], true
}

// Process decides whether pkt of layer rid is forwarded. Packets of unknown layers are dropped.
func (s *Switcher) Process(rid string, pkt *rtp.Packet) Result {
	i := s.index(rid)
	if i < 0 {
		return Result{}
	}
	s.ssrcs[i], s.seen[i] = pkt.SSRC, true
	var switched bool
	if s.cur != s.target && i == s.target && simulcast.IsKeyframe(s.codec, pkt.Payload) {
		s.cur, switched = i, true
	}
	if i != s.cur {
		return Result{}
	}
	return Result{Forward: true, SSRC: pkt.SSRC, Switched: switched}
}

func (s *Switcher) index(rid string) int {
	for i, r := range s.rids {
		if r == rid {
			return i
		}
	}
	return -1
}
