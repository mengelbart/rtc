package main

import (
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/webrtc-go/cmd/devserver/internal/switcher"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/feedback"
	"github.com/mengelbart/webrtc-go/media/keyframe"
	"github.com/mengelbart/webrtc-go/media/nack"
	"github.com/mengelbart/webrtc-go/media/simulcast"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const (
	rtpLogInterval = time.Second
	// serverSSRC is the sender SSRC of the RTCP the server originates towards publishers.
	serverSSRC = 1
	// publisherTick is how often due RTCP to a publisher is sent.
	publisherTick = 10 * time.Millisecond
	// rateWindow is the window of the layer bitrate estimate.
	rateWindow = time.Second
	// NACK timing towards publishers.
	nackInterval = 50 * time.Millisecond
	nackRetries  = 5
)

// publisher receives the tracks of one client.
type publisher struct {
	id        string
	log       *slog.Logger
	conn      *connection
	tracks    []*track
	midExtID  int
	resolver  *simulcast.Resolver
	onRTPHook func(hdr *rtp.Header, size int)
	// rtpLog rate-limits the per-SSRC RTP log, only used by onRTP.
	rtpLog map[uint32]*rtpLogState

	// mu guards everything below and the layers and downs of the tracks.
	mu      sync.Mutex
	ssrcs   map[uint32]*track
	unknown map[uint32]bool
	// fb records publisher packets for transport-cc, nil if not negotiated.
	fb *feedback.Recorder
}

// track is one published media stream.
type track struct {
	pub  *publisher
	kind jsep.Kind
	mid  string
	// pt and rtxPT are the payload types the publisher sends, rtxPT is zero without RTX.
	pt, rtxPT uint8
	// nack is set if the publisher answers NACKs.
	nack bool
	// rids are ordered from lowest to highest quality, a single empty rid without simulcast.
	rids  []string
	rates *switcher.Rates

	layers map[string]*layer
	// downs are the subscriptions, replaced as a whole on change.
	downs []*downTrack
}

// layer is one encoding of a track.
type layer struct {
	ssrc uint32
	// nack and keyframes are nil where the track does not use them.
	nack      *nack.Generator
	keyframes *keyframe.Requester
}

func newPublisher(id string, log *slog.Logger, o *offer) *publisher {
	p := &publisher{id: id, log: log, ssrcs: map[uint32]*track{}, unknown: map[uint32]bool{}, rtpLog: map[uint32]*rtpLogState{}}
	var ridExtID, repairedExtID int
	for _, m := range o.Media {
		if !m.accepted() || m.Direction == jsep.DirectionRecvOnly || m.Direction == jsep.DirectionInactive {
			continue
		}
		if p.midExtID == 0 {
			p.midExtID = m.MidExtID
		}
		if ridExtID == 0 {
			ridExtID = m.RIDExtID
		}
		if repairedExtID == 0 {
			repairedExtID = m.RepairedRIDExtID
		}
		if p.fb == nil && m.TransportCCExtID != 0 {
			p.fb, _ = feedback.New(feedback.Config{ExtensionID: uint8(m.TransportCCExtID), SenderSSRC: serverSSRC})
		}
		if !sendable(m) {
			continue
		}
		t := &track{pub: p, kind: m.Kind, mid: m.Mid, pt: m.Codec.PayloadType, rates: switcher.NewRates(rateWindow), layers: map[string]*layer{}}
		if t.kind == jsep.KindVideo {
			t.nack = slices.Contains(m.Codec.Feedback, jsep.FeedbackNACK)
			if m.RTX != nil {
				t.rtxPT = m.RTX.PayloadType
			}
		}
		if m.Simulcast != nil {
			for _, alts := range m.Simulcast.Send {
				t.rids = append(t.rids, alts[0].RID)
			}
		}
		if len(t.rids) == 0 {
			t.rids = []string{""}
		}
		p.tracks = append(p.tracks, t)
		for _, s := range m.SSRCs {
			p.ssrcs[s.SSRC] = t
		}
	}
	p.resolver = simulcast.NewResolver(uint8(ridExtID), uint8(repairedExtID))
	return p
}

func (p *publisher) close() {
	if p.conn != nil {
		p.conn.close()
	}
}

// trackOf returns the track of an inbound packet, learning SSRCs from the mid extension. The caller holds p.mu.
func (p *publisher) trackOf(h *rtp.Header) *track {
	if p.midExtID != 0 {
		if mid := string(h.GetExtension(uint8(p.midExtID))); mid != "" {
			for _, t := range p.tracks {
				if t.mid == mid {
					p.ssrcs[h.SSRC] = t
					return t
				}
			}
		}
	}
	t := p.ssrcs[h.SSRC]
	if t == nil && !p.unknown[h.SSRC] {
		p.unknown[h.SSRC] = true
		p.log.Warn("RTP stream without mid", "ssrc", h.SSRC)
	}
	return t
}

// receive attributes pkt to a track and layer and recovers retransmissions, which are returned as
// the original packet. ok is false for packets that are not forwarded. The caller holds p.mu.
func (p *publisher) receive(pkt *rtp.Packet, size int, now time.Time) (t *track, rid string, out *rtp.Packet, ok bool) {
	t = p.trackOf(&pkt.Header)
	if t == nil {
		return nil, "", nil, false
	}
	if t.rids[0] != "" {
		var known bool
		if rid, _, known = p.resolver.Resolve(&pkt.Header); !known || !slices.Contains(t.rids, rid) {
			return nil, "", nil, false
		}
	}
	l := t.layers[rid]
	repair := t.rtxPT != 0 && pkt.PayloadType == t.rtxPT
	switch {
	case repair:
		if l == nil {
			return nil, "", nil, false
		}
		// Padding-only probes carry no original sequence number.
		orig, err := nack.DecapsulateRTX(pkt, l.ssrc, t.pt)
		if err != nil {
			return nil, "", nil, false
		}
		pkt = orig
	case pkt.PayloadType != t.pt:
		return nil, "", nil, false
	case l == nil || l.ssrc != pkt.SSRC:
		l = p.newLayer(t, pkt.SSRC)
		t.layers[rid] = l
		p.log.Info("RTP stream", "ssrc", pkt.SSRC, "mid", t.mid, "kind", t.kind, "rid", rid)
	}
	if l.nack != nil && !l.nack.OnPacket(pkt.SequenceNumber, now) {
		return nil, "", nil, false
	}
	if !repair {
		t.rates.Add(rid, size, now)
	}
	if l.keyframes != nil && simulcast.IsKeyframe(simulcast.VP8, pkt.Payload) {
		l.keyframes.KeyframeReceived(now)
	}
	return t, rid, pkt, true
}

func (p *publisher) newLayer(t *track, ssrc uint32) *layer {
	l := &layer{ssrc: ssrc}
	if t.kind == jsep.KindVideo {
		l.keyframes = keyframe.NewRequester(keyframe.Config{SenderSSRC: serverSSRC, MediaSSRC: ssrc})
		if t.nack {
			l.nack = nack.NewGenerator(nack.GeneratorConfig{SenderSSRC: serverSSRC, MediaSSRC: ssrc, MinInterval: nackInterval, MaxRetries: nackRetries})
		}
	}
	return l
}

// onRTP handles one decrypted publisher packet and hands it to the subscriptions.
func (p *publisher) onRTP(in transport.Packet) {
	pkt := &rtp.Packet{}
	if err := pkt.Unmarshal(in.Data); err != nil {
		p.log.Debug("bad RTP packet", "err", err)
		return
	}
	if p.onRTPHook != nil {
		p.onRTPHook(&pkt.Header, len(in.Data))
	}
	p.logRTP(&pkt.Header, in)

	now := time.Now()
	p.mu.Lock()
	p.recordFeedback(in)
	t, rid, pkt, ok := p.receive(pkt, len(in.Data), now)
	var downs []*downTrack
	if ok {
		downs = t.downs
	}
	p.mu.Unlock()

	for _, d := range downs {
		if ssrc, need := d.forward(rid, pkt, now); need {
			p.requestKeyframe(t, ssrc)
		}
	}
}

// recordFeedback hands a publisher packet to the transport-cc recorder. The caller holds p.mu.
func (p *publisher) recordFeedback(in transport.Packet) {
	if p.fb == nil {
		return
	}
	if err := p.fb.Record(in.Data, in.Received, uint8(in.ECN)); err != nil && !errors.Is(err, feedback.ErrNoExtension) {
		p.log.Debug("record feedback", "err", err)
	}
}

// requestKeyframe asks for a keyframe of the layer of t with the given SSRC.
func (p *publisher) requestKeyframe(t *track, ssrc uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range t.layers {
		if l.ssrc == ssrc && l.keyframes != nil {
			l.keyframes.Request(time.Now())
		}
	}
}

// run sends the due transport-cc reports, NACKs and keyframe requests until the transport closes.
func (p *publisher) run() {
	tick := time.NewTicker(publisherTick)
	defer tick.Stop()
	for {
		select {
		case <-p.conn.closed:
			return
		case <-tick.C:
		}
		if !p.conn.isReady() {
			continue
		}
		for _, b := range p.dueRTCP(time.Now()) {
			if err := p.conn.t.WriteRTCP(b); err != nil {
				p.log.Debug("write RTCP", "err", err)
			}
		}
	}
}

// dueRTCP returns the marshaled compound packets to send at now.
func (p *publisher) dueRTCP(now time.Time) [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	var groups [][]rtcp.Packet
	if p.fb != nil {
		if pkts := p.fb.Poll(now); len(pkts) > 0 {
			groups = append(groups, pkts)
		}
	}
	for _, t := range p.tracks {
		for _, l := range t.layers {
			if l.nack != nil {
				if n := l.nack.Generate(now); n != nil {
					groups = append(groups, []rtcp.Packet{n})
				}
			}
			if l.keyframes != nil {
				if req := l.keyframes.Poll(now); req != nil {
					p.log.Debug("keyframe request", "ssrc", l.ssrc, "mid", t.mid)
					groups = append(groups, []rtcp.Packet{req})
				}
			}
		}
	}
	var out [][]byte
	for _, g := range groups {
		b, err := rtcp.Marshal(g)
		if err != nil {
			p.log.Debug("marshal RTCP", "err", err)
			continue
		}
		out = append(out, b)
	}
	return out
}

// rtpLogState counts the packets of one publisher SSRC since its last log line.
type rtpLogState struct {
	last    time.Time
	packets int
}

// logRTP logs at most one line per rtpLogInterval and publisher SSRC.
func (p *publisher) logRTP(hdr *rtp.Header, in transport.Packet) {
	st := p.rtpLog[hdr.SSRC]
	if st == nil {
		st = &rtpLogState{}
		p.rtpLog[hdr.SSRC] = st
	}
	st.packets++
	if in.Received.Sub(st.last) < rtpLogInterval {
		return
	}
	p.log.Info("RTP", "ssrc", hdr.SSRC, "pt", hdr.PayloadType, "seq", hdr.SequenceNumber, "ts", hdr.Timestamp, "size", len(in.Data), "packets", st.packets)
	st.last = in.Received
	st.packets = 0
}

// subscribe adds a subscription to the track.
func (t *track) subscribe(d *downTrack) {
	t.pub.mu.Lock()
	defer t.pub.mu.Unlock()
	t.downs = append(slices.Clip(t.downs), d)
}

// unsubscribe removes a subscription from the track.
func (t *track) unsubscribe(d *downTrack) {
	t.pub.mu.Lock()
	defer t.pub.mu.Unlock()
	t.downs = slices.DeleteFunc(slices.Clone(t.downs), func(x *downTrack) bool { return x == d })
}
