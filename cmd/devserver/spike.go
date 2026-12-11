package main

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/feedback"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const (
	rtpLogInterval = time.Second
	// pliSenderSSRC is the sender SSRC of keyframe requests the server originates.
	pliSenderSSRC = 1
	// feedbackSenderSSRC is the sender SSRC of transport-cc reports.
	feedbackSenderSSRC = 2
	// feedbackPollInterval is how often the recorder is asked for due reports.
	feedbackPollInterval = 10 * time.Millisecond
)

// spikeHandler answers publish offers with an ICE-lite, DTLS passive transport on the shared mux,
// logs the decrypted RTP and echoes each published track back over a server-offered subscriber transport.
type spikeHandler struct {
	log *slog.Logger
	// cfg is the transport configuration shared by all connections.
	cfg transport.Config
	// onRTP, if set, is called for every decrypted publisher RTP packet.
	onRTP func(hdr *rtp.Header, size int)

	mu      sync.Mutex
	clients map[string]*client
}

func newSpikeHandler(log *slog.Logger, cfg transport.Config) *spikeHandler {
	return &spikeHandler{log: log, cfg: cfg, clients: map[string]*client{}}
}

func (h *spikeHandler) Connect(Peer) {}

func (h *spikeHandler) Disconnect(p Peer) {
	h.mu.Lock()
	c := h.clients[p.ID()]
	delete(h.clients, p.ID())
	h.mu.Unlock()
	if c != nil {
		c.close()
	}
}

func (h *spikeHandler) client(p Peer) *client {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clients[p.ID()]
}

func (h *spikeHandler) Handle(p Peer, m Message) error {
	log := h.log.With("peer", p.ID())
	switch m.Type {
	case TypePublishOffer:
		return h.handlePublishOffer(p, m.SDP, log)
	case TypeSubscribeAnswer:
		c := h.client(p)
		if c == nil {
			return errors.New("subscribe-answer before publish-offer")
		}
		return c.handleSubscribeAnswer(m.SDP)
	case TypeCandidate:
		if m.Candidate == nil {
			return nil
		}
		c := h.client(p)
		if c == nil {
			return errors.New("candidate before publish-offer")
		}
		log.Debug("remote candidate", "target", m.Target, "candidate", m.Candidate.Candidate)
		return c.addCandidate(m.Target, m.Candidate.Candidate)
	default:
		return fmt.Errorf("unexpected message type %q", m.Type)
	}
}

func (h *spikeHandler) handlePublishOffer(p Peer, raw string, log *slog.Logger) error {
	log.Debug("publish offer\n" + raw)
	o, err := parseOffer(raw)
	if err != nil {
		return err
	}
	log.Info("publish offer", "media", len(o.Media), "ufrag", o.Remote.ICEUfrag)
	c := newClient(h, log, o)
	if len(c.tracks) == 0 {
		return errors.New("offer has no sendable VP8 or Opus media")
	}

	pub, err := c.newConnection("publish")
	if err != nil {
		return err
	}
	pub.t.OnRTP(c.onPubRTP)
	answer, err := buildAnswer(o, pub.t.LocalParameters())
	if err != nil {
		pub.close()
		return err
	}
	if err := pub.t.Start(o.Remote, transport.DTLSServer); err != nil {
		pub.close()
		return err
	}
	c.pub = pub
	if c.fb != nil {
		go c.feedbackLoop(pub)
	}

	sub, err := c.newConnection("subscribe")
	if err != nil {
		pub.close()
		return err
	}
	sub.t.OnRTCP(c.onSubRTCP)
	c.sub = sub
	c.subOffer = subscribeOffer(c.tracks, sub.t.LocalParameters())
	subOffer, err := jsep.Offer(c.subOffer)
	if err != nil {
		pub.close()
		sub.close()
		return err
	}

	h.mu.Lock()
	old := h.clients[p.ID()]
	h.clients[p.ID()] = c
	h.mu.Unlock()
	if old != nil {
		old.close()
	}

	log.Debug("publish answer\n" + answer)
	if err := p.Send(Message{Type: TypePublishAnswer, SDP: answer}); err != nil {
		return err
	}

	log.Debug("subscribe offer\n" + subOffer)
	return p.Send(Message{Type: TypeSubscribeOffer, SDP: subOffer})
}

// track is one published media stream echoed back to its publisher.
type track struct {
	kind jsep.Kind
	mid  string
	// pubPT is the payload type the publisher sends.
	pubPT uint8
	// outPT, outSSRC and the codec describe the stream on the subscriber transport.
	outPT   uint8
	outSSRC uint32
	codec   jsep.Codec
	// forwardRID is the lowest simulcast rid, the one browsers send without bandwidth feedback. Empty for a single stream.
	forwardRID string

	mu sync.Mutex
	// fwdSSRC is the publisher SSRC being forwarded, zero while unknown.
	fwdSSRC uint32
}

func (t *track) forwarded() uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fwdSSRC
}

// stream identifies a publisher SSRC.
type stream struct {
	track *track
	rid   string
}

// client holds the publisher and subscriber transports of one signaling peer.
type client struct {
	h   *spikeHandler
	log *slog.Logger

	tracks                            []*track
	midExtID, ridExtID, repairedExtID int

	pub, sub *connection
	// subOffer is the description the subscriber offer was written from.
	subOffer jsep.Local
	// fbMu guards fb, which records publisher packets and is polled from feedbackLoop.
	fbMu sync.Mutex
	fb   *feedback.Recorder
	// rtpLog rate-limits the per-SSRC RTP log, only used by onPubRTP.
	rtpLog map[uint32]*rtpLogState

	mu      sync.Mutex
	streams map[uint32]stream
	unknown map[uint32]bool
	// subStarted is set once the subscribe-answer is applied.
	subStarted bool
}

func newClient(h *spikeHandler, log *slog.Logger, o *offer) *client {
	c := &client{h: h, log: log, rtpLog: map[uint32]*rtpLogState{}, streams: map[uint32]stream{}, unknown: map[uint32]bool{}}
	for _, m := range o.Media {
		if !m.accepted() || m.Direction == jsep.DirectionRecvOnly || m.Direction == jsep.DirectionInactive {
			continue
		}
		if c.midExtID == 0 {
			c.midExtID = m.MidExtID
		}
		if c.ridExtID == 0 {
			c.ridExtID = m.RIDExtID
		}
		if c.repairedExtID == 0 {
			c.repairedExtID = m.RepairedRIDExtID
		}
		if c.fb == nil && m.TransportCCExtID != 0 {
			c.fb, _ = feedback.New(feedback.Config{ExtensionID: uint8(m.TransportCCExtID), SenderSSRC: feedbackSenderSSRC})
		}
		t := newTrack(m)
		if t == nil {
			continue
		}
		c.tracks = append(c.tracks, t)
		for _, s := range m.SSRCs {
			c.streams[s.SSRC] = stream{track: t}
		}
	}
	return c
}

func (c *client) newConnection(name string) (*connection, error) {
	log := c.log.With("transport", name)
	cfg := c.h.cfg
	cfg.Logger = log
	t, err := transport.New(cfg)
	if err != nil {
		return nil, err
	}
	conn := &connection{t: t, ready: make(chan struct{}), closed: make(chan struct{})}
	t.OnStateChange(func(s transport.State) {
		log.Info("transport state", "state", s)
		switch s {
		case transport.StateConnected:
			conn.readyOnce.Do(func() { close(conn.ready) })
		case transport.StateFailed, transport.StateClosed:
			conn.closeOnce.Do(func() { close(conn.closed) })
		}
	})
	return conn, nil
}

func (c *client) close() {
	if c.pub != nil {
		c.pub.close()
	}
	if c.sub != nil {
		c.sub.close()
	}
}

func (c *client) addCandidate(target, candidate string) error {
	conn := c.pub
	if target == TargetSubscribe {
		conn = c.sub
		c.mu.Lock()
		started := c.subStarted
		c.mu.Unlock()
		if !started {
			return nil
		}
	}
	return conn.t.AddRemoteCandidate(candidate)
}

func (c *client) handleSubscribeAnswer(raw string) error {
	c.log.Debug("subscribe answer\n" + raw)
	remote, role, err := parseSubscribeAnswer(raw, c.subOffer)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.subStarted {
		c.mu.Unlock()
		return errors.New("subscriber already negotiated")
	}
	c.subStarted = true
	c.mu.Unlock()
	if err := c.sub.t.Start(remote, role); err != nil {
		return err
	}
	go c.requestInitialKeyframes()
	return nil
}

// requestInitialKeyframes asks the publisher for keyframes once the subscriber is connected.
func (c *client) requestInitialKeyframes() {
	select {
	case <-c.sub.ready:
	case <-c.sub.closed:
		return
	}
	for _, t := range c.tracks {
		if t.kind == jsep.KindVideo {
			c.requestKeyframe(t)
		}
	}
}

// lookup returns the stream of an inbound publisher packet, learning SSRCs from the mid and rid extensions.
func (c *client) lookup(hdr *rtp.Header) (stream, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.streams[hdr.SSRC]; ok && (s.rid != "" || c.ridExtID == 0) {
		return s, true
	}
	ext := func(id int) string {
		if id == 0 {
			return ""
		}
		return string(hdr.GetExtension(uint8(id)))
	}
	mid, rid := ext(c.midExtID), ext(c.ridExtID)
	s, known := c.streams[hdr.SSRC]
	prevRID := s.rid
	if mid != "" {
		for _, t := range c.tracks {
			if t.mid == mid {
				s.track = t
			}
		}
	}
	if s.track == nil {
		if !c.unknown[hdr.SSRC] {
			c.unknown[hdr.SSRC] = true
			c.log.Warn("RTP stream without mid", "ssrc", hdr.SSRC)
		}
		return stream{}, false
	}
	if rid != "" {
		s.rid = rid
	}
	c.streams[hdr.SSRC] = s
	delete(c.unknown, hdr.SSRC)
	if !known || s.rid != prevRID {
		c.log.Info("RTP stream", "ssrc", hdr.SSRC, "mid", s.track.mid, "kind", s.track.kind, "rid", s.rid)
	}
	if s.rid == s.track.forwardRID {
		s.track.mu.Lock()
		s.track.fwdSSRC = hdr.SSRC
		s.track.mu.Unlock()
	}
	return s, true
}

// rtpLogState counts the packets of one publisher SSRC since its last log line.
type rtpLogState struct {
	last    time.Time
	packets int
}

// onPubRTP handles one decrypted publisher packet and forwards it to the subscriber.
func (c *client) onPubRTP(p transport.Packet) {
	pkt := p.Data
	hdr := &rtp.Header{}
	if _, err := hdr.Unmarshal(pkt); err != nil {
		c.log.Debug("bad RTP packet", "err", err)
		return
	}
	if c.h.onRTP != nil {
		c.h.onRTP(hdr, len(pkt))
	}
	c.recordFeedback(p)
	c.logRTP(hdr, p)
	s, ok := c.lookup(hdr)
	if !ok || s.rid != s.track.forwardRID || hdr.PayloadType != s.track.pubPT {
		return
	}
	select {
	case <-c.sub.ready:
	default:
		return
	}
	out := *hdr
	out.SSRC = s.track.outSSRC
	out.PayloadType = s.track.outPT
	out.Padding, out.PaddingSize = false, 0
	out.Extension, out.Extensions = false, nil
	out.CSRC = nil
	payload := pkt[hdr.MarshalSize() : len(pkt)-int(hdr.PaddingSize)]
	b, err := (&rtp.Packet{Header: out, Payload: payload}).Marshal()
	if err != nil {
		return
	}
	if _, err := c.sub.t.WriteRTP(b, transport.ECNNotECT); err != nil {
		c.log.Debug("forward RTP", "err", err)
	}
}

// recordFeedback hands a publisher packet to the transport-cc recorder.
func (c *client) recordFeedback(p transport.Packet) {
	if c.fb == nil {
		return
	}
	c.fbMu.Lock()
	defer c.fbMu.Unlock()
	if err := c.fb.Record(p.Data, p.Received, uint8(p.ECN)); err != nil && !errors.Is(err, feedback.ErrNoExtension) {
		c.log.Debug("record feedback", "err", err)
	}
}

// feedbackLoop writes the due transport-cc reports to the publisher until its transport closes.
func (c *client) feedbackLoop(pub *connection) {
	tick := time.NewTicker(feedbackPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-pub.closed:
			return
		case now := <-tick.C:
			c.fbMu.Lock()
			pkts := c.fb.Poll(now)
			c.fbMu.Unlock()
			if len(pkts) == 0 {
				continue
			}
			b, err := rtcp.Marshal(pkts)
			if err != nil {
				c.log.Debug("marshal feedback", "err", err)
				continue
			}
			if err := pub.t.WriteRTCP(b); err != nil {
				c.log.Debug("write feedback", "err", err)
			}
		}
	}
}

// logRTP logs at most one line per rtpLogInterval and publisher SSRC.
func (c *client) logRTP(hdr *rtp.Header, p transport.Packet) {
	st := c.rtpLog[hdr.SSRC]
	if st == nil {
		st = &rtpLogState{}
		c.rtpLog[hdr.SSRC] = st
	}
	st.packets++
	if p.Received.Sub(st.last) < rtpLogInterval {
		return
	}
	c.log.Info("RTP", "ssrc", hdr.SSRC, "pt", hdr.PayloadType, "seq", hdr.SequenceNumber, "ts", hdr.Timestamp, "size", len(p.Data), "packets", st.packets)
	st.last = p.Received
	st.packets = 0
}

// onSubRTCP forwards keyframe requests from the subscriber to the publisher.
func (c *client) onSubRTCP(p transport.Packet) {
	pkts, err := rtcp.Unmarshal(p.Data)
	if err != nil {
		return
	}
	for _, p := range pkts {
		var media []uint32
		switch p := p.(type) {
		case *rtcp.PictureLossIndication:
			media = []uint32{p.MediaSSRC}
		case *rtcp.FullIntraRequest:
			for _, e := range p.FIR {
				media = append(media, e.SSRC)
			}
		}
		for _, ssrc := range media {
			for _, t := range c.tracks {
				if t.outSSRC == ssrc {
					c.requestKeyframe(t)
				}
			}
		}
	}
}

// requestKeyframe sends a PLI for the forwarded stream of t to the publisher.
func (c *client) requestKeyframe(t *track) {
	ssrc := t.forwarded()
	if ssrc == 0 {
		return
	}
	select {
	case <-c.pub.ready:
	default:
		return
	}
	b, err := (&rtcp.PictureLossIndication{SenderSSRC: pliSenderSSRC, MediaSSRC: ssrc}).Marshal()
	if err != nil {
		return
	}
	c.log.Debug("PLI to publisher", "ssrc", ssrc, "mid", t.mid)
	if err := c.pub.t.WriteRTCP(b); err != nil {
		c.log.Debug("write PLI", "err", err)
	}
}

// connection is one transport and its connection state.
type connection struct {
	t transport.Transport
	// ready is closed once the transport first reaches StateConnected.
	ready     chan struct{}
	readyOnce sync.Once
	// closed is closed once the transport failed or closed.
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *connection) close() { _ = c.t.Close() }
