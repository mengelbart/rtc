package main

import (
	"encoding/binary"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/rtc/cmd/devserver/internal/switcher"
	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/media/keyframe"
	"github.com/mengelbart/rtc/media/nack"
	"github.com/mengelbart/rtc/media/pacer"
	"github.com/mengelbart/rtc/media/rewrite"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const (
	// upswitchHold is how long the budget has to fit a higher layer before switching to it.
	upswitchHold = 3 * time.Second
	// downswitchHold is how long the budget has to miss the selected layer before switching down. It
	// covers the rate cut and the higher layer rate that the keyframe of a switch causes.
	downswitchHold = time.Second
	// maxQueueDelay is the pacer queueing delay above which downswitchHold does not apply.
	maxQueueDelay = 300 * time.Millisecond
	// layerIdle is how long a selected layer can be silent before falling back to an active lower layer.
	layerIdle = 250 * time.Millisecond
	// rtxMinInterval is the minimum time between two retransmissions of one packet.
	rtxMinInterval = 50 * time.Millisecond
	// rtxPending is the number of retransmissions remembered while they wait in the pacer.
	rtxPending = 512
	// paddingSize is the padding of one probe packet.
	paddingSize = 255
)

// downTrack forwards one track to one subscriber.
type downTrack struct {
	log           *slog.Logger
	track         *track
	conn          *connection
	ssrc, rtxSSRC uint32

	mu sync.Mutex
	// pacer is nil until the subscriber accepted the track.
	pacer *pacer.Pacer
	rtx   bool
	// switcher is nil for audio.
	switcher *switcher.Switcher
	// responder is nil if NACKs are not answered.
	responder *nack.Responder
	rewriter  *rewrite.Rewriter
	vp8       vp8Rewriter
	// upSince is when the budget started to fit a higher layer, zero while it does not.
	upSince time.Time
	// downSince is when the budget stopped fitting the selected layer, zero while it fits.
	downSince time.Time
	rtxSeq    uint16
	// pending holds the latest retransmission of each packet, indexed by sequence number.
	pending [rtxPending]*rtp.Packet
	// lastTS is the timestamp of the latest forwarded packet, valid if sent.
	lastTS uint32
	sent   bool
}

func newDownTrack(log *slog.Logger, t *track, conn *connection) *downTrack {
	d := &downTrack{log: log, track: t, conn: conn, ssrc: rand.Uint32() | 1, rtxSSRC: rand.Uint32() | 1}
	clock := uint32(outAudioClock)
	if t.kind == jsep.KindVideo {
		clock = outVideoClock
		d.switcher = switcher.New(keyframe.VP8, t.rids)
	}
	d.rewriter = rewrite.New(d.ssrc, clock)
	return d
}

// activate starts forwarding through p once the subscriber answered the offer with the track. With
// CCFB, NACKs are only answered over RTX, since feedback for a retransmission with the original
// sequence number is ambiguous.
func (d *downTrack) activate(p *pacer.Pacer, rtx, ccfb bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pacer != nil {
		return
	}
	d.pacer, d.rtx = p, rtx
	if d.switcher != nil && (rtx || !ccfb) {
		cfg := nack.ResponderConfig{SSRC: d.ssrc}
		if rtx {
			cfg.RTX = &nack.RTX{SSRC: d.rtxSSRC, PayloadType: outRTXPT}
		}
		d.responder = nack.NewResponder(cfg)
	}
}

// forward rewrites and enqueues a publisher packet of layer rid if it is selected. need is true if
// a layer switch waits for a keyframe of ssrc.
func (d *downTrack) forward(rid string, pkt *rtp.Packet, now time.Time) (ssrc uint32, need bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pacer == nil || !d.conn.isReady() {
		return 0, false
	}
	pt := uint8(outAudioPT)
	if d.switcher == nil {
		d.rewriter.SwitchTo(pkt.SSRC)
	} else {
		pt = outVideoPT
		res := d.switcher.Process(rid, pkt)
		ssrc, need = d.switcher.KeyframeNeeded()
		if !res.Forward {
			return ssrc, need
		}
		if res.Switched {
			d.log.Info("layer switch", "track", d.track.mid, "publisher", d.track.pub.id, "rid", rid)
			d.rewriter.SwitchTo(res.SSRC)
			d.vp8.switchLayer()
		}
	}
	h := rtp.Header{Version: 2, Marker: pkt.Marker, PayloadType: pt, SequenceNumber: pkt.SequenceNumber, Timestamp: pkt.Timestamp, SSRC: pkt.SSRC}
	if !d.rewriter.Rewrite(&h, now) {
		return ssrc, need
	}
	out := &rtp.Packet{Header: h, Payload: slices.Clone(pkt.Payload)}
	if d.switcher != nil && len(d.track.rids) > 1 {
		out.Payload = d.vp8.rewrite(out.Payload)
	}
	if len(out.Payload) == 0 {
		out.Padding, out.PaddingSize = true, paddingSize
	}
	if d.responder != nil {
		d.responder.Record(out, now)
	}
	d.lastTS, d.sent = h.Timestamp, true
	d.enqueue(out)
	return ssrc, need
}

// enqueue hands pkt to the pacer. The caller holds d.mu.
func (d *downTrack) enqueue(pkt *rtp.Packet) {
	if err := d.pacer.Enqueue(pkt); err != nil {
		d.log.Debug("enqueue", "err", err)
	}
}

// retransmit answers a NACK of the subscriber.
func (d *downTrack) retransmit(n *rtcp.TransportLayerNack, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.responder == nil {
		return
	}
	for _, pkt := range d.responder.HandleNACK(n, rtxMinInterval, now) {
		seq := pkt.SequenceNumber
		if d.rtx {
			// An RTX payload starts with the original sequence number.
			seq = binary.BigEndian.Uint16(pkt.Payload)
		}
		last := &d.pending[seq%rtxPending]
		if *last != nil && d.pacer.Queued(*last) && originalSeq(*last, d.rtx) == seq {
			continue
		}
		*last = pkt
		if d.rtx {
			// Probes share the sequence number space of the retransmissions.
			pkt.SequenceNumber = d.rtxSeq
			d.rtxSeq++
		}
		d.enqueue(pkt)
	}
}

// originalSeq returns the media sequence number that the retransmission pkt repairs.
func originalSeq(pkt *rtp.Packet, rtx bool) uint16 {
	if rtx {
		return binary.BigEndian.Uint16(pkt.Payload)
	}
	return pkt.SequenceNumber
}

// probe enqueues one padding-only packet on the RTX stream and returns its size, 0 if the stream
// cannot carry probes.
func (d *downTrack) probe() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.rtx || !d.sent {
		return 0
	}
	pkt := &rtp.Packet{Header: rtp.Header{
		Version: 2, Padding: true, PaddingSize: paddingSize, PayloadType: outRTXPT,
		SequenceNumber: d.rtxSeq, Timestamp: d.lastTS, SSRC: d.rtxSSRC,
	}}
	d.rtxSeq++
	size := pkt.MarshalSize()
	d.enqueue(pkt)
	return size
}

// currentSource returns the publisher SSRC being forwarded.
func (d *downTrack) currentSource() (uint32, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rewriter.Source()
}

// allocate selects the video layer for a budget in bit/s and the queueing delay in the pacer. It
// returns the bitrate being forwarded and the bitrate a higher layer would need, which equals
// current on the highest active layer.
func (d *downTrack) allocate(budget uint64, queueDelay time.Duration, now time.Time) (current, wanted uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.switcher == nil {
		return 0, 0
	}
	rates := d.track.rates
	index := func(rid string) int { return slices.Index(d.track.rids, rid) }
	prev := d.switcher.Target()
	fits := d.switcher.SetTargetBitrate(budget, rates, now)
	// Switching up needs headroom.
	headroom := budget
	if budget != math.MaxUint64 {
		headroom = budget / 10 * 9
	}
	up := d.switcher.SetTargetBitrate(headroom, rates, now)
	target := prev
	if index(fits) >= index(prev) {
		d.downSince = time.Time{}
	} else if d.downSince.IsZero() {
		d.downSince = now
	}
	switch {
	case index(up) > index(prev):
		if d.upSince.IsZero() {
			d.upSince = now
		}
		if now.Sub(d.upSince) >= upswitchHold {
			target, d.upSince = up, time.Time{}
		}
	case index(fits) < index(prev):
		d.upSince = time.Time{}
		if now.Sub(d.downSince) >= downswitchHold || queueDelay > maxQueueDelay {
			target, d.downSince = fits, time.Time{}
		}
	default:
		d.upSince = time.Time{}
	}
	rid, ok := d.switcher.Current()
	if ok && now.Sub(rates.LastPacket(rid)) >= layerIdle {
		// The rate window can still include a layer that the publisher stopped sending.
		for i := min(index(rid)-1, index(fits)); i >= 0; i-- {
			lower := d.track.rids[i]
			if now.Sub(rates.LastPacket(lower)) < layerIdle {
				target, d.upSince, d.downSince = lower, time.Time{}, time.Time{}
				break
			}
		}
	}
	d.switcher.SetTarget(target)

	if !ok {
		return 0, 0
	}
	current = rates.Bitrate(rid, now)
	wanted = current
	for _, higher := range d.track.rids[index(rid)+1:] {
		if r := rates.Bitrate(higher, now); r > 0 {
			return current, r / 8 * 10
		}
	}
	return current, wanted
}
