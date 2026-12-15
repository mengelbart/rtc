// Package feedback records received RTP packets and builds the RTCP congestion
// control feedback a remote sender needs for its bandwidth estimation.
//
// A Recorder owns no goroutine and no clock. The application passes every
// received packet to Record, asks Next when a report is due, calls Poll with
// the current time and writes the returned RTCP packets itself.
package feedback

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// Format selects the feedback wire format.
type Format int

const (
	// TransportCC is the transport-wide congestion control feedback of
	// draft-holmer-rmcat-transport-wide-cc-extensions-01, an rtcp.TransportLayerCC.
	TransportCC Format = iota
)

// Defaults of Config.
const (
	DefaultInterval   = 50 * time.Millisecond
	DefaultMaxPackets = 500
	DefaultMaxSize    = 1200
)

// ErrNoExtension is returned by Record for a packet without the
// transport-wide sequence number extension.
var ErrNoExtension = errors.New("feedback: packet has no transport-wide sequence number")

// Config configures a Recorder.
type Config struct {
	// Format is the report format.
	Format Format
	// ExtensionID is the negotiated id of the transport-wide sequence number header extension.
	ExtensionID uint8
	// SenderSSRC is the SSRC written as sender of the reports.
	SenderSSRC uint32
	// Interval is the time from the oldest unreported packet to the report. Zero means DefaultInterval.
	Interval time.Duration
	// MaxPackets makes a report due at once when this many packets or sequence numbers are unreported.
	// Zero means DefaultMaxPackets.
	MaxPackets int
	// MaxSize is the largest size in bytes of one RTCP packet, including padding.
	// Zero means DefaultMaxSize. Otherwise, it must be at least 24.
	MaxSize int
}

// record is one received packet.
type record struct {
	// seq is the unwrapped transport-wide sequence number.
	seq    int64
	at     time.Time
	ssrc   uint32
	rtpSeq uint16
	ecn    uint8
}

// Recorder collects received packets and builds feedback reports from them.
// It is not safe for concurrent use.
type Recorder struct {
	cfg Config

	started bool
	// highest is the highest unwrapped sequence number seen.
	highest int64
	// next is one past the highest sequence number covered by a report.
	next    int64
	pending []record
	fbCount uint8
}

// New returns a Recorder for cfg.
func New(cfg Config) (*Recorder, error) {
	if cfg.Format != TransportCC {
		return nil, fmt.Errorf("feedback: unsupported format %d", cfg.Format)
	}
	if cfg.ExtensionID < 1 || cfg.ExtensionID > 14 {
		return nil, fmt.Errorf("feedback: invalid extension id %d", cfg.ExtensionID)
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.MaxPackets <= 0 {
		cfg.MaxPackets = DefaultMaxPackets
	}
	if cfg.MaxSize == 0 {
		cfg.MaxSize = DefaultMaxSize
	}
	if cfg.MaxSize < minReportSize {
		return nil, fmt.Errorf("feedback: max size %d is below the minimum of %d bytes", cfg.MaxSize, minReportSize)
	}
	return &Recorder{cfg: cfg}, nil
}

// Record stores a received RTP packet. at is the receive time and ecn the two
// ECN bits of the IP header, as in transport.Packet. A packet seen twice keeps
// its first arrival.
func (r *Recorder) Record(pkt []byte, at time.Time, ecn uint8) error {
	var h rtp.Header
	if _, err := h.Unmarshal(pkt); err != nil {
		return err
	}
	ext := h.GetExtension(r.cfg.ExtensionID)
	if len(ext) != 2 {
		return ErrNoExtension
	}
	seq := r.unwrap(uint16(ext[0])<<8 | uint16(ext[1]))
	r.pending = append(r.pending, record{seq: seq, at: at, ssrc: h.SSRC, rtpSeq: h.SequenceNumber, ecn: ecn})
	return nil
}

func (r *Recorder) unwrap(seq uint16) int64 {
	if !r.started {
		r.started = true
		r.highest = int64(seq)
		r.next = r.highest
		return r.highest
	}
	u := r.highest + int64(int16(seq-uint16(r.highest)))
	r.highest = max(r.highest, u)
	return u
}

// Pending returns the number of recorded packets not yet reported.
func (r *Recorder) Pending() int { return len(r.pending) }

// Next returns the time the next report is due, or the zero time if no packet
// is pending. It is the oldest pending arrival plus the interval, or that
// arrival itself once MaxPackets packets or sequence numbers are pending.
func (r *Recorder) Next() time.Time {
	if len(r.pending) == 0 {
		return time.Time{}
	}
	oldest, hi := r.pending[0].at, r.pending[0].seq
	lo := min(r.next, hi)
	for _, p := range r.pending[1:] {
		if p.at.Before(oldest) {
			oldest = p.at
		}
		lo, hi = min(lo, p.seq), max(hi, p.seq)
	}
	if len(r.pending) >= r.cfg.MaxPackets || hi-lo+1 >= int64(r.cfg.MaxPackets) {
		return oldest
	}
	return oldest.Add(r.cfg.Interval)
}

// Poll returns the reports due at now and marks their packets as reported.
// It returns nil if no report is due. Packets that arrive after a report
// covered a higher sequence number are reported in separate contiguous runs.
func (r *Recorder) Poll(now time.Time) []rtcp.Packet {
	next := r.Next()
	if next.IsZero() || now.Before(next) {
		return nil
	}
	return r.Flush()
}

// Flush returns reports for all pending packets regardless of the interval.
func (r *Recorder) Flush() []rtcp.Packet {
	recs := r.pending
	r.pending = nil
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].seq < recs[j].seq })
	recs = dedup(recs)
	split := sort.Search(len(recs), func(i int) bool { return recs[i].seq >= r.next })
	var out []rtcp.Packet
	for late := recs[:split]; len(late) > 0; {
		// A gap in a late report would mark previously reported packets as lost.
		end := contiguousRunLen(late)
		for run := late[:end]; len(run) > 0; {
			pkt, n := r.buildTransportCC(run[0].seq, run)
			out = append(out, pkt)
			run = run[n:]
		}
		late = late[end:]
	}
	for forward := recs[split:]; len(forward) > 0; {
		pkt, n := r.buildTransportCC(r.next, forward)
		out = append(out, pkt)
		if n == 0 {
			r.next += int64(pkt.PacketStatusCount)
		} else {
			r.next = forward[n-1].seq + 1
		}
		forward = forward[n:]
	}
	return out
}

// contiguousRunLen returns the number of records before the first gap in recs.
func contiguousRunLen(recs []record) int {
	for i := 1; i < len(recs); i++ {
		if recs[i].seq != recs[i-1].seq+1 {
			return i
		}
	}
	return len(recs)
}

// dedup keeps the earliest arrival of each sequence number in recs, which is sorted by seq.
func dedup(recs []record) []record {
	out := recs[:0]
	for _, p := range recs {
		if n := len(out); n > 0 && out[n-1].seq == p.seq {
			if p.at.Before(out[n-1].at) {
				out[n-1] = p
			}
			continue
		}
		out = append(out, p)
	}
	return out
}
