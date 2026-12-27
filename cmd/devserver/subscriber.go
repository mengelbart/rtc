package main

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/mengelbart/cca/rtpcc"
	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/media/keyframe"
	"github.com/mengelbart/rtc/media/pacer"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtcp"
)

// allocationTick is how often layers are selected and probes are sent.
const allocationTick = 20 * time.Millisecond

// section is one m-section of a subscriber offer. Sections are never removed or reused.
type section struct {
	mid  string
	kind jsep.Kind
	// down is nil once the track was removed.
	down *downTrack
}

// subscriber sends the tracks of the other clients to one client over a server-offered transport.
// Offers are serialized: at most one is in flight and changes made meanwhile go into the next one.
type subscriber struct {
	log           *slog.Logger
	peer          Peer
	conn          *connection
	newController rtpcc.NewControllerFunc
	sessionID     uint64

	mu       sync.Mutex
	sections []*section
	version  uint64
	// offered is the offer in flight and offeredDowns its subscriptions by m-section.
	offered      *jsep.Local
	offeredDowns []*downTrack
	// changed is set if the sections differ from the latest offer.
	changed bool
	// pacer is set once the first answer started the transport.
	pacer *pacer.Pacer
	// ccfb is set if the pacer relies on CCFB, fixed by the first answer.
	ccfb   bool
	cancel context.CancelFunc
}

func newSubscriber(log *slog.Logger, peer Peer, conn *connection, ctrl rtpcc.NewControllerFunc) *subscriber {
	s := &subscriber{log: log, peer: peer, conn: conn, newController: ctrl, sessionID: rand.Uint64() >> 1}
	conn.t.OnRTCP(s.onRTCP)
	return s
}

// add subscribes to tracks. The offer is sent by negotiate.
func (s *subscriber) add(tracks []*track) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range tracks {
		d := newDownTrack(s.log, t, s.conn)
		s.sections = append(s.sections, &section{mid: strconv.Itoa(len(s.sections)), kind: t.kind, down: d})
		t.subscribe(d)
		s.changed = true
	}
}

// remove unsubscribes from the tracks of p.
func (s *subscriber) remove(p *publisher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sec := range s.sections {
		if d := sec.down; d != nil && d.track.pub == p {
			d.track.unsubscribe(d)
			sec.down = nil
			s.changed = true
		}
	}
}

// negotiate offers the changed sections, unless an offer is in flight.
func (s *subscriber) negotiate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offer()
}

// offer is negotiate with s.mu held.
func (s *subscriber) offer() {
	if !s.changed || s.offered != nil {
		return
	}
	local := subscribeOffer(s.sections, s.conn.t.LocalParameters())
	local.SessionID, local.SessionVersion = s.sessionID, s.version
	sdp, err := jsep.Offer(local)
	if err != nil {
		s.log.Error("subscribe offer", "err", err)
		return
	}
	s.version++
	s.changed = false
	s.offered = &local
	s.offeredDowns = s.offeredDowns[:0]
	for _, sec := range s.sections {
		s.offeredDowns = append(s.offeredDowns, sec.down)
	}
	s.log.Debug("subscribe offer\n" + sdp)
	if err := s.peer.Send(Message{Type: TypeSubscribeOffer, SDP: sdp}); err != nil {
		s.log.Warn("send subscribe offer", "err", err)
	}
}

func (s *subscriber) handleAnswer(raw string) error {
	s.log.Debug("subscribe answer\n" + raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offered == nil {
		return errors.New("subscribe-answer without an offer")
	}
	offered := *s.offered
	s.offered = nil
	a, err := parseSubscribeAnswer(raw, offered)
	if err != nil {
		return err
	}
	if s.pacer == nil {
		if err := s.start(a); err != nil {
			return err
		}
	} else if s.ccfb && !a.ccfb && slices.Contains(a.receiving, true) {
		return errors.New("subscribe-answer drops CCFB")
	}
	for i, d := range s.offeredDowns {
		if d != nil && a.receiving[i] {
			d.activate(s.pacer, a.rtx[i], s.ccfb)
		}
	}
	s.offer()
	return nil
}

// start connects the transport and starts the pacer. The caller holds s.mu.
func (s *subscriber) start(a subscribeAnswer) error {
	if err := s.conn.t.Start(a.remote, a.role); err != nil {
		return err
	}
	ctrl := s.newController
	opts := pacer.Options{Logger: s.log}
	switch {
	case a.useCCFB():
		s.ccfb = true
		// Without the extension the client has nothing to report in transport-cc.
	case a.transportCC:
		opts.TransportCCExtensionID = outTransportCC
	default:
		ctrl = nil
	}
	s.pacer = pacer.New(ctrl, s.conn.t.WriteRTP, opts)
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	p := s.pacer
	go func() {
		if err := p.Run(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, transport.ErrClosed) {
			s.log.Warn("pacer", "err", err)
		}
	}()
	go s.run(ctx, p)
	return nil
}

func (s *subscriber) addCandidate(c string) error {
	s.mu.Lock()
	started := s.pacer != nil
	s.mu.Unlock()
	if !started {
		return nil
	}
	return s.conn.t.AddRemoteCandidate(c)
}

func (s *subscriber) close() {
	s.mu.Lock()
	for _, sec := range s.sections {
		if sec.down != nil {
			sec.down.track.unsubscribe(sec.down)
		}
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.conn.close()
}

// downs returns the current subscriptions.
func (s *subscriber) downs() []*downTrack {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*downTrack
	for _, sec := range s.sections {
		if sec.down != nil {
			out = append(out, sec.down)
		}
	}
	return out
}

// onRTCP feeds congestion control feedback to the pacer and handles NACKs and keyframe requests.
func (s *subscriber) onRTCP(in transport.Packet) {
	pkts, err := rtcp.Unmarshal(in.Data)
	if err != nil {
		return
	}
	s.mu.Lock()
	p := s.pacer
	s.mu.Unlock()
	if p == nil {
		return
	}
	if err := p.HandleRTCP(pkts, time.Now()); err != nil {
		s.log.Debug("feedback", "err", err)
	}
	downs := s.downs()
	for _, pkt := range pkts {
		if n, ok := pkt.(*rtcp.TransportLayerNack); ok {
			for _, d := range downs {
				if d.ssrc == n.MediaSSRC {
					d.retransmit(n, time.Now())
				}
			}
		}
	}
	for _, ssrc := range keyframe.Requests(pkts) {
		for _, d := range downs {
			if source, ok := d.currentSource(); ok && d.ssrc == ssrc {
				d.track.pub.requestKeyframe(d.track, source)
			}
		}
	}
}

// run selects layers from the pacer's rate and probes for bandwidth until ctx is done.
func (s *subscriber) run(ctx context.Context, p *pacer.Pacer) {
	tick := time.NewTicker(allocationTick)
	defer tick.Stop()
	// budget holds the probe bytes not sent yet.
	var budget float64
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !s.conn.isReady() {
			continue
		}
		budget += float64(s.allocate(p.Rate(), p.QueuedBytes(), time.Now())) / 8 * allocationTick.Seconds()
		budget = s.probe(budget)
	}
}

// allocate splits rate between the video tracks while queued bytes wait in the pacer. It returns the
// rate to fill with probes, which lets the estimate of an application-limited sender grow to the
// next layer.
func (s *subscriber) allocate(rate uint64, queued int, now time.Time) uint64 {
	var audio uint64
	var videos []*downTrack
	for _, d := range s.downs() {
		if d.track.kind == jsep.KindAudio {
			audio += d.track.rates.Bitrate("", now)
		} else {
			videos = append(videos, d)
		}
	}
	if len(videos) == 0 {
		return 0
	}
	share := uint64(math.MaxUint64)
	if rate > 0 {
		share = 0
		if rate > audio {
			share = (rate - audio) / uint64(len(videos))
		}
	}
	var queueDelay time.Duration
	if rate > 0 {
		queueDelay = time.Duration(float64(queued) * 8 / float64(rate) * float64(time.Second))
	}
	current, wanted := audio, audio
	for _, d := range videos {
		c, w := d.allocate(share, queueDelay, now)
		current, wanted = current+c, wanted+w
	}
	if limit := min(rate, wanted); limit > current {
		return limit - current
	}
	return 0
}

// probe sends probe packets for budget bytes and returns the rest.
func (s *subscriber) probe(budget float64) float64 {
	for _, d := range s.downs() {
		for budget >= paddingSize {
			n := d.probe()
			if n == 0 {
				break
			}
			budget -= float64(n)
		}
	}
	// Unused budget does not accumulate.
	return min(budget, paddingSize)
}
