// Package rewrite maps RTP packets of one or more input streams onto one
// output stream with a fixed SSRC.
//
// A forwarder uses it to send a simulcast layer, or any other input stream, to
// a subscriber and to switch between them. Output sequence numbers stay
// contiguous across a switch, gaps caused by real loss are preserved, and
// timestamps keep increasing by the wall-clock time that passed, converted
// with the clock rate.
//
// A Rewriter is not safe for concurrent use. It starts no goroutines, reads
// no clock and does not allocate on the hot path. RTCP of the input streams
// (sender reports) is not rewritten, and NACKs from the subscriber are
// mapped back with Rewriter.Unmap.
package rewrite

import (
	"encoding/binary"
	"time"

	"github.com/pion/rtp"
)

// maxEpochs is the number of source switches Unmap can still resolve.
const maxEpochs = 8

// settleDist is the distance in packets past the start of an epoch after
// which packets from before the switch are no longer expected. It is also
// how far back Unmap resolves output sequence numbers.
const settleDist = 1 << 14

// epoch is a run of output sequence numbers taken from one input source.
type epoch struct {
	ssrc      uint32
	firstOut  uint16
	seqOffset uint16 // output = input + seqOffset
	settled   bool   // the epoch spans more than settleDist output numbers
}

// Rewriter rewrites packets of the current input source onto the output SSRC.
type Rewriter struct {
	outSSRC   uint32
	clockRate uint32

	source  uint32
	hasSrc  bool
	pending bool // the next packet of source starts a new epoch

	tsOffset uint32 // output timestamp = input + tsOffset
	baseIn   uint16 // first input sequence number of the current epoch

	started bool
	highOut uint16
	highTS  uint32
	highAt  time.Time

	epochs [maxEpochs]epoch // ring, newest at head-1
	nEpoch int
	head   int
}

// New returns a Rewriter that writes SSRC outSSRC. clockRate is the RTP
// clock rate in Hz of the stream, used to advance timestamps across a switch.
// No packet is forwarded before SwitchTo selects a source.
func New(outSSRC, clockRate uint32) *Rewriter {
	return &Rewriter{outSSRC: outSSRC, clockRate: clockRate}
}

// SSRC returns the output SSRC.
func (r *Rewriter) SSRC() uint32 { return r.outSSRC }

// Source returns the current input SSRC and whether one is selected.
func (r *Rewriter) Source() (uint32, bool) { return r.source, r.hasSrc }

// SwitchTo makes ssrc the current input source. Packets of every other
// source are dropped from now on. The switch takes effect at the first packet
// of ssrc, which continues the output sequence numbers and advances the
// timestamp by the time since the last forwarded packet. Packets of ssrc
// with a sequence number below that first packet are dropped.
// Selecting the current source again does nothing.
func (r *Rewriter) SwitchTo(ssrc uint32) {
	if r.hasSrc && r.source == ssrc {
		return
	}
	r.source, r.hasSrc, r.pending = ssrc, true, true
}

// Rewrite rewrites h in place and reports whether the packet is to be
// forwarded. now is the arrival time of the packet. A false result leaves h
// unchanged.
func (r *Rewriter) Rewrite(h *rtp.Header, now time.Time) bool {
	seq, ts, ok := r.rewrite(h.SSRC, h.SequenceNumber, h.Timestamp, now)
	if !ok {
		return false
	}
	h.SSRC, h.SequenceNumber, h.Timestamp = r.outSSRC, seq, ts
	return true
}

// RewritePacket is like Rewrite for a marshaled RTP packet. It only touches
// the fixed header, so extensions and payload are left as they are. It
// returns false for packets shorter than the fixed header.
func (r *Rewriter) RewritePacket(b []byte, now time.Time) bool {
	if len(b) < 12 {
		return false
	}
	seq, ts, ok := r.rewrite(
		binary.BigEndian.Uint32(b[8:12]),
		binary.BigEndian.Uint16(b[2:4]),
		binary.BigEndian.Uint32(b[4:8]),
		now,
	)
	if !ok {
		return false
	}
	binary.BigEndian.PutUint16(b[2:4], seq)
	binary.BigEndian.PutUint32(b[4:8], ts)
	binary.BigEndian.PutUint32(b[8:12], r.outSSRC)
	return true
}

func (r *Rewriter) rewrite(ssrc uint32, seq uint16, ts uint32, now time.Time) (uint16, uint32, bool) {
	if !r.hasSrc || ssrc != r.source {
		return 0, 0, false
	}
	if r.pending {
		r.startEpoch(seq, ts, now)
	}
	e := &r.epochs[(r.head+maxEpochs-1)%maxEpochs]
	if !e.settled && int16(seq-r.baseIn) < 0 {
		return 0, 0, false
	}
	outSeq := seq + e.seqOffset
	if !e.settled && outSeq-e.firstOut > settleDist {
		e.settled = true
	}
	outTS := ts + r.tsOffset
	if !r.started || int16(outSeq-r.highOut) > 0 {
		r.started, r.highOut, r.highTS, r.highAt = true, outSeq, outTS, now
	}
	return outSeq, outTS, true
}

// startEpoch maps the first packet of a new source behind the last output.
func (r *Rewriter) startEpoch(seq uint16, ts uint32, now time.Time) {
	r.pending = false
	r.baseIn = seq
	e := epoch{ssrc: r.source, firstOut: seq}
	if r.started {
		e.firstOut = r.highOut + 1
		r.tsOffset = r.highTS + r.elapsed(now) - ts
	}
	e.seqOffset = e.firstOut - seq
	r.epochs[r.head] = e
	r.head = (r.head + 1) % maxEpochs
	if r.nEpoch < maxEpochs {
		r.nEpoch++
	}
}

// elapsed returns the time since the last forwarded packet in clock ticks,
// at least one so that timestamps keep increasing.
func (r *Rewriter) elapsed(now time.Time) uint32 {
	d := now.Sub(r.highAt)
	if d <= 0 || r.clockRate == 0 {
		return 1
	}
	rate := int64(r.clockRate)
	ticks := int64(d/time.Second)*rate + int64(d%time.Second)*rate/int64(time.Second)
	if ticks < 1 {
		return 1
	}
	return uint32(ticks)
}

// Unmap maps an output sequence number, for example from a NACK of the
// subscriber, back to the input SSRC and sequence number it was taken from.
// It returns false if the number was not forwarded yet, is more than 2^14
// behind the highest forwarded one, or belongs to a source switch older than
// the last eight. It does not know whether the packet itself was forwarded
// or lost before the rewriter, so callers keep their own send history for
// retransmissions.
func (r *Rewriter) Unmap(outSeq uint16) (ssrc uint32, seq uint16, ok bool) {
	if !r.started || int16(outSeq-r.highOut) > 0 || r.highOut-outSeq >= settleDist {
		return 0, 0, false
	}
	for i := 0; i < r.nEpoch; i++ {
		e := &r.epochs[(r.head+2*maxEpochs-1-i)%maxEpochs]
		if e.settled || int16(outSeq-e.firstOut) >= 0 {
			return e.ssrc, outSeq - e.seqOffset, true
		}
	}
	return 0, 0, false
}
