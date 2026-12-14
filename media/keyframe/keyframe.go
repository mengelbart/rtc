// Package keyframe detects keyframes and generates rate-limited PLI and FIR requests for one
// media source.
//
// Starts tells whether an RTP payload starts a keyframe.
// A Requester coalesces keyframe needs from many subscribers into at most one
// outgoing request per minimum interval and retries until a keyframe arrives.
// It takes the current time as an argument, starts no goroutines and has no
// timer: the application sleeps until Next and then calls Poll.
package keyframe

import (
	"time"

	"github.com/pion/rtcp"
)

// Default values for Config.
const (
	DefaultMinInterval  = 300 * time.Millisecond
	DefaultRetryTimeout = time.Second
)

// Config configures a Requester.
type Config struct {
	// SenderSSRC is the sender SSRC of generated packets.
	SenderSSRC uint32
	// MediaSSRC is the SSRC of the source that should produce keyframes.
	MediaSSRC uint32
	// UseFIR selects FIR instead of PLI.
	UseFIR bool
	// MinInterval is the minimum time between two sent requests. Zero selects DefaultMinInterval.
	MinInterval time.Duration
	// RetryTimeout is the time to wait before retrying an unanswered request,
	// subject to MinInterval.
	// Zero selects DefaultRetryTimeout.
	RetryTimeout time.Duration
}

// Requester tracks keyframe requests for one media SSRC. It is not safe for concurrent use.
type Requester struct {
	cfg Config

	pending  bool      // a request is waiting to be sent
	awaiting bool      // a request was sent and no keyframe has arrived yet
	sent     bool      // lastSent is valid
	lastSent time.Time // time of the last sent request
	firSeq   uint8     // sequence number of the next FIR
}

// NewRequester returns a Requester for cfg.
func NewRequester(cfg Config) *Requester {
	if cfg.MinInterval <= 0 {
		cfg.MinInterval = DefaultMinInterval
	}
	if cfg.RetryTimeout <= 0 {
		cfg.RetryTimeout = DefaultRetryTimeout
	}
	return &Requester{cfg: cfg}
}

// MediaSSRC returns the SSRC this Requester requests keyframes for.
func (r *Requester) MediaSSRC() uint32 { return r.cfg.MediaSSRC }

// SetFIR switches between FIR (true) and PLI (false) for later requests.
func (r *Requester) SetFIR(fir bool) { r.cfg.UseFIR = fir }

// Request reports that a keyframe is needed. A request made while one is already
// pending or awaiting a keyframe is coalesced into it.
func (r *Requester) Request(now time.Time) {
	if r.pending || r.awaiting {
		return
	}
	r.pending = true
}

// KeyframeReceived reports that a keyframe arrived and clears pending and awaiting requests.
func (r *Requester) KeyframeReceived(now time.Time) {
	r.pending = false
	r.awaiting = false
}

// Next returns when Poll will next produce a packet. It reports false if nothing is due.
// A zero time means due immediately.
func (r *Requester) Next() (time.Time, bool) {
	switch {
	case r.pending:
		if !r.sent {
			return time.Time{}, true
		}
		return r.lastSent.Add(r.cfg.MinInterval), true
	case r.awaiting:
		return r.lastSent.Add(max(r.cfg.RetryTimeout, r.cfg.MinInterval)), true
	}
	return time.Time{}, false
}

// Poll returns the request to send at now, or nil if none is due.
// Every packet it returns, including a retry, carries a fresh FIR sequence number.
func (r *Requester) Poll(now time.Time) rtcp.Packet {
	due, ok := r.Next()
	if !ok || now.Before(due) {
		return nil
	}
	r.pending = false
	r.awaiting = true
	r.sent = true
	r.lastSent = now
	if r.cfg.UseFIR {
		seq := r.firSeq
		r.firSeq++
		return &rtcp.FullIntraRequest{
			SenderSSRC: r.cfg.SenderSSRC,
			MediaSSRC:  r.cfg.MediaSSRC,
			FIR:        []rtcp.FIREntry{{SSRC: r.cfg.MediaSSRC, SequenceNumber: seq}},
		}
	}
	return &rtcp.PictureLossIndication{SenderSSRC: r.cfg.SenderSSRC, MediaSSRC: r.cfg.MediaSSRC}
}

// Requests returns the media SSRCs that pkts ask keyframes for, without duplicates.
func Requests(pkts []rtcp.Packet) []uint32 {
	var out []uint32
	add := func(ssrc uint32) {
		for _, s := range out {
			if s == ssrc {
				return
			}
		}
		out = append(out, ssrc)
	}
	for _, p := range pkts {
		switch p := p.(type) {
		case *rtcp.PictureLossIndication:
			add(p.MediaSSRC)
		case *rtcp.FullIntraRequest:
			for _, e := range p.FIR {
				add(e.SSRC)
			}
		}
	}
	return out
}

// RequestsFromBytes unmarshals a compound RTCP packet and returns Requests of it.
func RequestsFromBytes(raw []byte) ([]uint32, error) {
	pkts, err := rtcp.Unmarshal(raw)
	if err != nil {
		return nil, err
	}
	return Requests(pkts), nil
}
