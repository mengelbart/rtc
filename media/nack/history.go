package nack

import (
	"time"

	"github.com/pion/rtp"
)

const maxHistorySize = 1 << 15

// entry is one stored packet.
type entry struct {
	valid  bool
	seq    int64 // Extended sequence number, including the wrap cycle.
	sent   time.Time
	lastRT time.Time
	pkt    rtp.Packet
}

// History is a bounded ring buffer of sent packets of one SSRC, keyed by
// sequence number. It is not safe for concurrent use.
type History struct {
	buf     []entry
	newest  int64
	started bool
}

// NewHistory returns a History holding about size packets. The capacity is
// rounded up to a power of two and capped at 32768.
func NewHistory(size int) *History {
	n := 1
	for n < size && n < maxHistorySize {
		n <<= 1
	}
	return &History{buf: make([]entry, n)}
}

// Cap returns the capacity in packets.
func (h *History) Cap() int { return len(h.buf) }

// Add stores a deep copy of pkt with its send time. Packets outside the
// current history window are ignored. Storing the same sequence number
// again within the window replaces the entry.
func (h *History) Add(pkt *rtp.Packet, sent time.Time) {
	seq := pkt.SequenceNumber
	if !h.started {
		h.newest = int64(seq)
		h.started = true
	}
	// Interpret the 16-bit difference relative to the newest packet.
	delta := int64(int16(seq - uint16(h.newest)))
	if delta <= -int64(len(h.buf)) {
		return
	}
	extended := h.newest + delta
	h.newest = max(h.newest, extended)
	e := &h.buf[int(seq)&(len(h.buf)-1)]
	*e = entry{valid: true, seq: extended, sent: sent, pkt: *pkt.Clone()}
}

// Get returns the stored packet and its send time. The packet is owned by the
// history and must not be modified.
func (h *History) Get(seq uint16) (*rtp.Packet, time.Time, bool) {
	e := h.lookup(seq)
	if e == nil {
		return nil, time.Time{}, false
	}
	return &e.pkt, e.sent, true
}

func (h *History) lookup(seq uint16) *entry {
	age := int(uint16(h.newest) - seq)
	if !h.started || age >= len(h.buf) {
		return nil
	}
	e := &h.buf[int(seq)&(len(h.buf)-1)]
	if !e.valid || e.seq != h.newest-int64(age) {
		return nil
	}
	return e
}
