// Package pacer queues outgoing RTP packets and sends them when a
// mengelbart/cca congestion controller allows it.
//
// The application creates one Pacer per sending transport, runs Run on its own
// goroutine, passes outgoing packets to Enqueue and received RTCP to
// HandleRTCP. A Pacer is safe for concurrent use.
package pacer

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/pion/rtcpfb"
	"github.com/mengelbart/cca/rtpcc"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// Defaults of Options.
const (
	DefaultMaxDatagramSize = 1200
	DefaultMaxQueue        = 1024
	DefaultFeedbackTimeout = 500 * time.Millisecond
)

// maxBackoff limits the doubling of the feedback timeout.
const maxBackoff = 4

// ErrQueueFull is returned by Enqueue if the queue holds MaxQueue packets.
var ErrQueueFull = errors.New("pacer: queue full")

// WriteFunc sends one marshaled RTP packet, usually (*transport.Conn).WriteRTP.
// The packet is only valid until it returns.
type WriteFunc func(packet []byte, ecn transport.ECN) (sent time.Time, err error)

// Options configures a Pacer.
type Options struct {
	// TransportCCExtensionID is the negotiated id of the transport-wide
	// sequence number header extension. Zero writes no extension, which is
	// only useful with feedback that identifies packets by RTP sequence number.
	TransportCCExtensionID uint8
	// ECN is the codepoint every packet is sent with.
	ECN transport.ECN
	// MaxDatagramSize is the packet size the controller plans with. Zero means DefaultMaxDatagramSize.
	MaxDatagramSize int
	// MaxQueue is the number of packets the queue holds. Zero means DefaultMaxQueue.
	MaxQueue int
	// FeedbackTimeout is the time without feedback after which one packet is
	// sent despite a full congestion window. It doubles until feedback arrives.
	// Zero means DefaultFeedbackTimeout.
	FeedbackTimeout time.Duration
	// Tracer receives controller events, it may be nil.
	Tracer cca.Tracer
	// Logger receives write errors, nil means slog.Default.
	Logger *slog.Logger
}

// Pacer is a send queue gated by a congestion controller.
type Pacer struct {
	opts  Options
	write WriteFunc
	epoch time.Time
	// wake signals Run that the queue or the feedback state changed.
	wake chan struct{}

	mu     sync.Mutex
	sender *rtpcc.Sender // nil sends unpaced
	conv   rtcpfb.Converter
	queue  []*rtp.Packet
	// queued holds the packets in queue.
	queued map[*rtp.Packet]struct{}
	// seq is the next transport-wide sequence number without a sender.
	seq uint16
	// lastActivity is the time of the latest send or feedback report.
	lastActivity time.Time
	backoff      int
}

// New returns a Pacer writing to write. ctrl creates the congestion
// controller. If it is nil, packets are sent unpaced and feedback is ignored.
// A controller needs feedback from the receiver to keep sending.
func New(ctrl rtpcc.NewControllerFunc, write WriteFunc, opts Options) *Pacer {
	if opts.MaxDatagramSize <= 0 {
		opts.MaxDatagramSize = DefaultMaxDatagramSize
	}
	if opts.MaxQueue <= 0 {
		opts.MaxQueue = DefaultMaxQueue
	}
	if opts.FeedbackTimeout <= 0 {
		opts.FeedbackTimeout = DefaultFeedbackTimeout
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	p := &Pacer{
		opts:   opts,
		write:  write,
		epoch:  time.Now(),
		wake:   make(chan struct{}, 1),
		queued: map[*rtp.Packet]struct{}{},
	}
	if ctrl != nil {
		p.sender = rtpcc.NewSender(ctrl, opts.MaxDatagramSize, opts.Tracer)
	}
	return p
}

// Enqueue appends a media, retransmission or padding packet to the send queue.
// The Pacer keeps pkt and sets its transport-wide sequence number, the caller
// must not use it afterwards.
func (p *Pacer) Enqueue(pkt *rtp.Packet) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queue) >= p.opts.MaxQueue {
		return ErrQueueFull
	}
	p.queue = append(p.queue, pkt)
	p.queued[pkt] = struct{}{}
	p.signal()
	return nil
}

// Queued reports whether pkt, as passed to Enqueue, is still waiting to be sent.
func (p *Pacer) Queued(pkt *rtp.Packet) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.queued[pkt]
	return ok
}

// QueuedBytes returns the size of the packets waiting to be sent.
func (p *Pacer) QueuedBytes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	size := 0
	for _, pkt := range p.queue {
		size += pkt.MarshalSize()
	}
	return size
}

// HandleRTCP processes the transport-cc and CCFB reports in pkts, received at
// now. Other packets are ignored.
func (p *Pacer) HandleRTCP(pkts []rtcp.Packet, now time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sender == nil {
		return nil
	}
	var errs []error
	for _, pkt := range pkts {
		fb, ok, err := p.conv.Packet(pkt)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		p.sender.OnFeedback(p.ccaTime(now), fb)
		p.lastActivity, p.backoff = now, 0
		p.signal()
	}
	return errors.Join(errs...)
}

// Rate returns the controller's target rate in bit/s, or 0 if unknown.
func (p *Pacer) Rate() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sender == nil {
		return 0
	}
	return p.sender.PacingRate()
}

// Run sends queued packets and handles loss timeouts until ctx is done or the
// transport is closed. Only one Run may be active.
func (p *Pacer) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pkt, seq, wake := p.next(time.Now())
		if pkt != nil {
			if err := p.send(pkt, seq); errors.Is(err, transport.ErrClosed) {
				return err
			}
			continue
		}
		var expired <-chan time.Time
		if !wake.IsZero() {
			timer.Reset(time.Until(wake))
			expired = timer.C
		}
		select {
		case <-ctx.Done():
		case <-p.wake:
		case <-expired:
		}
	}
}

// next returns the next packet to write and its sequence number. If none may
// be sent, it returns the time to call it again, zero if only a signal helps.
func (p *Pacer) next(now time.Time) ([]byte, uint64, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var wake time.Time
	wakeAt := func(t time.Time) {
		if wake.IsZero() || t.Before(wake) {
			wake = t
		}
	}
	if p.sender != nil {
		if t, ok := p.sender.LossTime(); ok && !t.After(p.ccaTime(now)) {
			p.sender.OnTimeout(p.ccaTime(now))
		}
		if t, ok := p.sender.LossTime(); ok {
			wakeAt(p.goTime(t))
		}
	}
	for len(p.queue) > 0 {
		probe := false
		if p.sender != nil {
			ok, t, hasWake := p.sender.Ready(p.ccaTime(now))
			switch {
			case ok:
			case hasWake:
				wakeAt(p.goTime(t))
				return nil, 0, wake
			default:
				due := p.lastActivity.Add(p.opts.FeedbackTimeout << p.backoff)
				if now.Before(due) {
					wakeAt(due)
					return nil, 0, wake
				}
				probe = true
			}
		}
		pkt := p.queue[0]
		p.queue[0] = nil
		p.queue = p.queue[1:]
		delete(p.queued, pkt)
		out, seq, err := p.prepare(pkt, now)
		if err != nil {
			p.opts.Logger.Warn("pacer: dropping packet", "ssrc", pkt.SSRC, "error", err)
			continue
		}
		if probe {
			p.backoff = min(p.backoff+1, maxBackoff)
		}
		return out, seq, wake
	}
	return nil, 0, wake
}

// prepare numbers and marshals pkt and records it as sent. The caller holds p.mu.
func (p *Pacer) prepare(pkt *rtp.Packet, now time.Time) ([]byte, uint64, error) {
	id := p.opts.TransportCCExtensionID
	// Set a placeholder first, the sender needs the final size.
	if id != 0 {
		if err := rtcpfb.SetTransportSeq(&pkt.Header, id, p.seq); err != nil {
			return nil, 0, err
		}
	}
	buf, err := pkt.Marshal()
	if err != nil {
		return nil, 0, err
	}
	p.lastActivity = now
	if p.sender == nil {
		p.seq++
		return buf, 0, nil
	}
	seq := p.sender.OnSent(p.ccaTime(now), pkt.SSRC, pkt.SequenceNumber, len(buf))
	if id != 0 {
		err = rtcpfb.SetTransportSeq(&pkt.Header, id, uint16(seq)) //nolint:gosec // wire value wraps
		if err == nil {
			_, err = pkt.MarshalTo(buf)
		}
		if err != nil {
			p.sender.Remove(seq)
			return nil, 0, err
		}
	}
	return buf, seq, nil
}

func (p *Pacer) send(pkt []byte, seq uint64) error {
	_, err := p.write(pkt, p.opts.ECN)
	if err == nil {
		return nil
	}
	p.opts.Logger.Debug("pacer: write failed", "error", err)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sender != nil {
		p.sender.Remove(seq)
	}
	return err
}

func (p *Pacer) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Pacer) ccaTime(t time.Time) cca.Time { return cca.Time(t.Sub(p.epoch)) }

func (p *Pacer) goTime(t cca.Time) time.Time { return p.epoch.Add(time.Duration(t)) }
