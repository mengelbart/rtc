package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mengelbart/webrtc-go/internal/demux"
	"github.com/mengelbart/webrtc-go/internal/dtls"
	"github.com/mengelbart/webrtc-go/internal/ice"
	"github.com/mengelbart/webrtc-go/internal/sdpmodel"
	"github.com/mengelbart/webrtc-go/internal/srtp"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const (
	dtlsHandshakeTimeout = 30 * time.Second
	rtpLogInterval       = time.Second
	// pliSenderSSRC is the sender SSRC of keyframe requests the server originates.
	pliSenderSSRC = 1
)

// spikeHandler answers publish offers with an ICE-lite, DTLS passive transport on the shared mux,
// logs the decrypted RTP and echoes each published track back over a server-offered subscriber transport.
type spikeHandler struct {
	log  *slog.Logger
	ice  ice.Config
	cert *dtls.Certificate
	// onRTP, if set, is called for every decrypted publisher RTP packet.
	onRTP func(hdr *rtp.Header, size int)

	mu      sync.Mutex
	clients map[string]*client
}

func newSpikeHandler(log *slog.Logger, cfg ice.Config, cert *dtls.Certificate) *spikeHandler {
	return &spikeHandler{log: log, ice: cfg, cert: cert, clients: map[string]*client{}}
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
	log.Info("publish offer", "media", len(o.Media), "ufrag", o.ICE.Ufrag)
	c := newClient(h, log, o)
	if len(c.tracks) == 0 {
		return errors.New("offer has no sendable VP8 or Opus media")
	}

	pub, err := c.newConnection("publish")
	if err != nil {
		return err
	}
	answer, err := buildAnswer(o, answerParams{
		ICE:         pub.transport.LocalCredentials(),
		Candidates:  pub.transport.LocalCandidates(),
		Fingerprint: h.cert.Fingerprint(),
	})
	if err != nil {
		pub.close()
		return err
	}
	if err := pub.transport.Start(o.ICE); err != nil {
		pub.close()
		return err
	}
	c.pub = pub

	sub, err := c.newConnection("subscribe")
	if err != nil {
		pub.close()
		return err
	}
	c.sub = sub
	subOffer := buildSubscribeOffer(c.tracks, answerParams{
		ICE:         sub.transport.LocalCredentials(),
		Candidates:  sub.transport.LocalCandidates(),
		Fingerprint: h.cert.Fingerprint(),
	})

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
	go c.runPublisher(o.Fingerprint)

	log.Debug("subscribe offer\n" + subOffer)
	return p.Send(Message{Type: TypeSubscribeOffer, SDP: subOffer})
}

// track is one published media stream echoed back to its publisher.
type track struct {
	kind sdpmodel.Kind
	mid  string
	// pubPT is the payload type the publisher sends.
	pubPT uint8
	// outPT, outSSRC and the codec describe the stream on the subscriber transport.
	outPT   uint8
	outSSRC uint32
	codec   outCodec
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
	remoteFingerprint                 string

	pub, sub *connection

	mu      sync.Mutex
	streams map[uint32]stream
	unknown map[uint32]bool
	// subStarted is set once the subscribe-answer is applied.
	subStarted bool
}

func newClient(h *spikeHandler, log *slog.Logger, o *offer) *client {
	c := &client{h: h, log: log, remoteFingerprint: o.Fingerprint, streams: map[uint32]stream{}, unknown: map[uint32]bool{}}
	for _, m := range o.Media {
		if !m.accepted() || m.Direction == sdpmodel.DirectionRecvOnly || m.Direction == sdpmodel.DirectionInactive {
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
	t, err := ice.NewLite(c.h.ice)
	if err != nil {
		return nil, err
	}
	log := c.log.With("transport", name)
	t.OnStateChange(func(s ice.State) { log.Info("ICE state", "state", s) })
	ctx, cancel := context.WithCancel(context.Background())
	return &connection{transport: t, cancel: cancel, ctx: ctx, ready: make(chan struct{}), log: log}, nil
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
	return conn.transport.AddRemoteCandidate(candidate)
}

func (c *client) handleSubscribeAnswer(raw string) error {
	c.log.Debug("subscribe answer\n" + raw)
	creds, fingerprint, err := parseSubscribeAnswer(raw, c.tracks)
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
	if err := c.sub.transport.Start(creds); err != nil {
		return err
	}
	go c.runSubscriber(fingerprint)
	return nil
}

func (c *client) runPublisher(remoteFingerprint string) {
	c.pub.run(c.h.cert, remoteFingerprint, c.onPubRTP, func(r srtp.RTCPReader) { drainRTCP(r, c.log) })
}

func (c *client) runSubscriber(remoteFingerprint string) {
	go func() {
		select {
		case <-c.sub.ready:
			for _, t := range c.tracks {
				if t.kind == sdpmodel.KindVideo {
					c.requestKeyframe(t)
				}
			}
		case <-c.sub.ctx.Done():
		}
	}()
	c.sub.run(c.h.cert, remoteFingerprint, nil, c.onSubRTCP)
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
	if !known || s.rid == rid {
		c.log.Info("RTP stream", "ssrc", hdr.SSRC, "mid", s.track.mid, "kind", s.track.kind, "rid", s.rid)
	}
	if s.rid == s.track.forwardRID {
		s.track.mu.Lock()
		s.track.fwdSSRC = hdr.SSRC
		s.track.mu.Unlock()
	}
	return s, true
}

// onPubRTP handles one decrypted publisher packet and forwards it to the subscriber.
func (c *client) onPubRTP(hdr *rtp.Header, pkt []byte) {
	if c.h.onRTP != nil {
		c.h.onRTP(hdr, len(pkt))
	}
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
	if _, err := c.sub.sess().WriteRTP(&out, payload); err != nil {
		c.log.Debug("forward RTP", "err", err)
	}
}

// onSubRTCP forwards keyframe requests from the subscriber to the publisher.
func (c *client) onSubRTCP(r srtp.RTCPReader) {
	buf := make([]byte, 1500)
	for {
		n, err := r.Read(buf)
		if err != nil {
			return
		}
		pkts, err := rtcp.Unmarshal(buf[:n])
		if err != nil {
			continue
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
	if _, err := c.pub.sess().WriteRTCP(b); err != nil {
		c.log.Debug("write PLI", "err", err)
	}
}

// connection is one ICE, DTLS and SRTP pipeline.
type connection struct {
	transport ice.Transport
	ctx       context.Context
	cancel    context.CancelFunc
	log       *slog.Logger

	// ready is closed once SRTP is keyed and srtp is set.
	ready chan struct{}
	srtp  srtp.Session
}

func (c *connection) sess() srtp.Session { return c.srtp }

func (c *connection) close() {
	c.cancel()
	_ = c.transport.Close()
}

// run connects the transport and reads RTP and RTCP until it closes.
func (c *connection) run(cert *dtls.Certificate, remoteFingerprint string, onRTP func(*rtp.Header, []byte), onRTCP func(srtp.RTCPReader)) {
	log := c.log
	conn, err := c.transport.Conn(c.ctx)
	if err != nil {
		log.Warn("ICE did not connect", "err", err)
		return
	}
	log.Info("ICE connected", "local", conn.LocalAddr(), "remote", conn.RemoteAddr())

	dm := demux.New(conn, demux.KindDTLS, demux.KindRTP, demux.KindRTCP)
	defer dm.Close()

	hctx, cancel := context.WithTimeout(c.ctx, dtlsHandshakeTimeout)
	d, err := dtls.Accept(hctx, dm.Endpoint(demux.KindDTLS), dtls.Config{
		Certificate:       cert,
		RemoteFingerprint: remoteFingerprint,
	})
	cancel()
	if err != nil {
		log.Warn("DTLS failed", "err", err)
		return
	}
	defer d.Close()

	sess, err := srtp.New(srtp.Config{
		Keys:    d,
		Profile: d.SRTPProtectionProfile(),
		RTP:     dm.Endpoint(demux.KindRTP),
		RTCP:    dm.Endpoint(demux.KindRTCP),
	})
	if err != nil {
		log.Warn("SRTP setup failed", "err", err)
		return
	}
	defer sess.Close()
	log.Info("DTLS connected", "srtp_profile", fmt.Sprintf("%#04x", d.SRTPProtectionProfile()))
	c.srtp = sess
	close(c.ready)

	go func() {
		for {
			r, err := sess.AcceptRTP()
			if err != nil {
				return
			}
			go readRTP(r, onRTP, log)
		}
	}()
	go func() {
		for {
			r, err := sess.AcceptRTCP()
			if err != nil {
				return
			}
			if onRTCP != nil {
				go onRTCP(r)
			}
		}
	}()

	select {
	case <-c.ctx.Done():
	case <-dm.Done():
	}
	log.Info("transport closed")
}

// readRTP passes the packets of one stream to onRTP and logs at most one line per rtpLogInterval.
func readRTP(r srtp.RTPReader, onRTP func(*rtp.Header, []byte), log *slog.Logger) {
	if onRTP == nil {
		return
	}
	log = log.With("ssrc", r.SSRC())
	buf := make([]byte, 1500)
	var last time.Time
	packets := 0
	for {
		n, hdr, err := r.ReadRTP(buf)
		if err != nil {
			return
		}
		onRTP(hdr, buf[:n])
		packets++
		if now := time.Now(); now.Sub(last) >= rtpLogInterval {
			log.Info("RTP", "pt", hdr.PayloadType, "seq", hdr.SequenceNumber, "ts", hdr.Timestamp, "size", n, "packets", packets)
			last = now
			packets = 0
		}
	}
}

func drainRTCP(r srtp.RTCPReader, log *slog.Logger) {
	log.Debug("new RTCP stream", "ssrc", r.SSRC())
	buf := make([]byte, 1500)
	for {
		if _, err := r.Read(buf); err != nil {
			return
		}
	}
}
