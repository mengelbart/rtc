// Package feedback records received RTP packets and builds the RTCP congestion
// control feedback a remote sender needs for its bandwidth estimation, either
// transport-cc or CCFB (RFC 8888). Only CCFB carries ECN.
//
// A Recorder owns no goroutine and no clock. The application passes every
// received packet to Record, asks Next when a report is due, calls Poll with
// the current time and writes the returned RTCP packets itself.
package feedback

import (
	"errors"
	"fmt"
	"maps"
	"slices"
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
	// CCFB is the congestion control feedback of RFC 8888, an
	// rtcp.CCFeedbackReport. It carries ECN and identifies packets by SSRC and
	// RTP sequence number.
	CCFB
)

// Defaults of Config.
const (
	DefaultInterval   = 50 * time.Millisecond
	DefaultMaxPackets = 500
	DefaultMaxSize    = 1200
)

// maxSSRCs is the number of SSRCs a CCFB Recorder keeps state for.
const maxSSRCs = 256

// ErrNoExtension is returned by Record for a packet without the
// transport-wide sequence number extension.
var ErrNoExtension = errors.New("feedback: packet has no transport-wide sequence number")

// Config configures a Recorder.
type Config struct {
	// Format is the report format.
	Format Format
	// ExtensionID is the negotiated id of the transport-wide sequence number
	// header extension. It is only used with TransportCC.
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
	// seq is the unwrapped transport-wide sequence number, or the unwrapped RTP
	// sequence number with CCFB.
	seq  int64
	at   time.Time
	ssrc uint32
	ecn  uint8
}

// sequence is one sequence number space with its unreported packets.
type sequence struct {
	// highest is the highest unwrapped sequence number seen.
	highest int64
	// next is one past the highest sequence number covered by a report.
	next int64
	// last is the arrival time of the latest recorded packet.
	last    time.Time
	pending []record
}

// Recorder collects received packets and builds feedback reports from them.
// It is not safe for concurrent use.
type Recorder struct {
	cfg Config

	// seqs holds one sequence per SSRC with CCFB, and only the key 0 with TransportCC.
	seqs    map[uint32]*sequence
	fbCount uint8
}

// New returns a Recorder for cfg.
func New(cfg Config) (*Recorder, error) {
	switch cfg.Format {
	case TransportCC:
		if cfg.ExtensionID < 1 || cfg.ExtensionID > 14 {
			return nil, fmt.Errorf("feedback: invalid extension id %d", cfg.ExtensionID)
		}
	case CCFB:
	default:
		return nil, fmt.Errorf("feedback: unsupported format %d", cfg.Format)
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
	return &Recorder{cfg: cfg, seqs: map[uint32]*sequence{}}, nil
}

// Record stores a received RTP packet. at is the receive time and ecn the two
// ECN bits of the IP header, as in transport.Packet. A packet seen twice keeps
// its first arrival. With CCFB, a new SSRC beyond 256 replaces the one that was
// idle longest, including its unreported packets.
func (r *Recorder) Record(pkt []byte, at time.Time, ecn uint8) error {
	var h rtp.Header
	if _, err := h.Unmarshal(pkt); err != nil {
		return err
	}
	key, seq := h.SSRC, h.SequenceNumber
	if r.cfg.Format == TransportCC {
		ext := h.GetExtension(r.cfg.ExtensionID)
		if len(ext) != 2 {
			return ErrNoExtension
		}
		key, seq = 0, uint16(ext[0])<<8|uint16(ext[1])
	}
	s := r.seqs[key]
	if s == nil {
		if len(r.seqs) >= maxSSRCs {
			r.evict()
		}
		s = &sequence{highest: int64(seq), next: int64(seq)}
		r.seqs[key] = s
	}
	s.last = at
	s.pending = append(s.pending, record{seq: s.unwrap(seq), at: at, ssrc: h.SSRC, ecn: ecn & 3})
	return nil
}

// evict drops the sequence that was idle longest.
func (r *Recorder) evict() {
	var oldest uint32
	var last time.Time
	for key, s := range r.seqs {
		if last.IsZero() || s.last.Before(last) {
			oldest, last = key, s.last
		}
	}
	delete(r.seqs, oldest)
}

func (s *sequence) unwrap(seq uint16) int64 {
	u := s.highest + int64(int16(seq-uint16(s.highest)))
	s.highest = max(s.highest, u)
	return u
}

// take removes the pending packets and returns them sorted by sequence number
// without duplicates, split into those below next and the others.
func (s *sequence) take() (late, forward []record) {
	recs := s.pending
	s.pending = nil
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].seq < recs[j].seq })
	recs = dedup(recs)
	split := sort.Search(len(recs), func(i int) bool { return recs[i].seq >= s.next })
	return recs[:split], recs[split:]
}

// Pending returns the number of recorded packets not yet reported.
func (r *Recorder) Pending() int {
	n := 0
	for _, s := range r.seqs {
		n += len(s.pending)
	}
	return n
}

// Next returns the time the next report is due, or the zero time if no packet
// is pending. It is the oldest pending arrival plus the interval, or that
// arrival itself once MaxPackets packets or sequence numbers are pending.
func (r *Recorder) Next() time.Time {
	var oldest time.Time
	packets, span := 0, int64(0)
	for _, s := range r.seqs {
		if len(s.pending) == 0 {
			continue
		}
		hi := s.pending[0].seq
		lo := min(s.next, hi)
		for _, p := range s.pending {
			if oldest.IsZero() || p.at.Before(oldest) {
				oldest = p.at
			}
			lo, hi = min(lo, p.seq), max(hi, p.seq)
		}
		packets += len(s.pending)
		span += hi - lo + 1
	}
	if packets == 0 {
		return time.Time{}
	}
	if packets >= r.cfg.MaxPackets || span >= int64(r.cfg.MaxPackets) {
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
	return r.flush(now)
}

// Flush returns reports for all pending packets regardless of the interval.
// The report timestamp of CCFB is the latest pending arrival.
func (r *Recorder) Flush() []rtcp.Packet { return r.flush(time.Time{}) }

func (r *Recorder) flush(now time.Time) []rtcp.Packet {
	if r.cfg.Format == CCFB {
		return r.flushCCFB(now)
	}
	if s := r.seqs[0]; s != nil {
		return r.flushTransportCC(s)
	}
	return nil
}

func (r *Recorder) flushTransportCC(s *sequence) []rtcp.Packet {
	late, forward := s.take()
	var out []rtcp.Packet
	for len(late) > 0 {
		// A gap in a late report would mark previously reported packets as lost.
		end := contiguousRunLen(late)
		for run := late[:end]; len(run) > 0; {
			pkt, n := r.buildTransportCC(run[0].seq, run)
			out = append(out, pkt)
			run = run[n:]
		}
		late = late[end:]
	}
	for len(forward) > 0 {
		pkt, n := r.buildTransportCC(s.next, forward)
		out = append(out, pkt)
		if n == 0 {
			s.next += int64(pkt.PacketStatusCount)
		} else {
			s.next = forward[n-1].seq + 1
		}
		forward = forward[n:]
	}
	return out
}

func (r *Recorder) flushCCFB(now time.Time) []rtcp.Packet {
	for _, s := range r.seqs {
		for _, p := range s.pending {
			if p.at.After(now) {
				now = p.at
			}
		}
	}
	b := ccfbBuilder{sender: r.cfg.SenderSSRC, budget: r.cfg.MaxSize &^ 3, now: now}
	for _, ssrc := range slices.Sorted(maps.Keys(r.seqs)) {
		s := r.seqs[ssrc]
		if len(s.pending) == 0 {
			continue
		}
		late, forward := s.take()
		for len(late) > 0 {
			end := contiguousRunLen(late)
			b.add(ssrc, late[0].seq, late[:end])
			late = late[end:]
		}
		if len(forward) > 0 {
			b.add(ssrc, s.next, forward)
			s.next = forward[len(forward)-1].seq + 1
		}
	}
	return b.packets()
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

// ecnCE is the congestion experienced codepoint.
const ecnCE = 3

// dedup keeps the earliest arrival of each sequence number in recs, which is
// sorted by seq. It is marked CE if any of its duplicates is.
func dedup(recs []record) []record {
	out := recs[:0]
	for _, p := range recs {
		if n := len(out); n > 0 && out[n-1].seq == p.seq {
			first := &out[n-1]
			ce := first.ecn == ecnCE || p.ecn == ecnCE
			if p.at.Before(first.at) {
				*first = p
			}
			if ce {
				first.ecn = ecnCE
			}
			continue
		}
		out = append(out, p)
	}
	return out
}
