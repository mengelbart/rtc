package nack

import (
	"encoding/binary"
	"errors"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// RTX holds the RFC 4588 parameters of a retransmission stream.
type RTX struct {
	// SSRC is the SSRC of the RTX stream.
	SSRC uint32
	// PayloadType is the payload type negotiated for RTX.
	PayloadType uint8
}

// ResponderConfig configures a Responder.
type ResponderConfig struct {
	// SSRC is the media SSRC whose packets are recorded and answered.
	SSRC uint32
	// RTX enables RFC 4588 retransmissions. When nil, packets are resent as is.
	RTX *RTX
	// HistorySize is the number of packets kept, default 512.
	HistorySize int
	// MaxAge drops requests for packets sent longer ago, zero means no limit.
	MaxAge time.Duration
}

// Responder answers NACKs for one outgoing stream. It is not safe for
// concurrent use.
type Responder struct {
	cfg    ResponderConfig
	hist   *History
	rtxSeq uint16
}

// NewResponder returns a Responder for cfg.SSRC.
func NewResponder(cfg ResponderConfig) *Responder {
	if cfg.HistorySize <= 0 {
		cfg.HistorySize = 512
	}
	return &Responder{cfg: cfg, hist: NewHistory(cfg.HistorySize)}
}

// SetRTXSequenceNumber sets the sequence number of the next RTX packet.
func (r *Responder) SetRTXSequenceNumber(seq uint16) { r.rtxSeq = seq }

// Record stores a sent media packet. Packets of other SSRCs are ignored.
func (r *Responder) Record(pkt *rtp.Packet, now time.Time) {
	if pkt.SSRC != r.cfg.SSRC {
		return
	}
	r.hist.Add(pkt, now)
}

// HandleNACK returns the packets to send for n. It does nothing if n is for a
// different media SSRC. Packets missing from the history, older than MaxAge or
// already retransmitted less than minInterval ago are skipped. Callers
// usually pass the current RTT as minInterval.
func (r *Responder) HandleNACK(n *rtcp.TransportLayerNack, minInterval time.Duration, now time.Time) []*rtp.Packet {
	if n.MediaSSRC != r.cfg.SSRC {
		return nil
	}
	var out []*rtp.Packet
	for _, pair := range n.Nacks {
		pair.Range(func(seq uint16) bool {
			if p := r.retransmit(seq, minInterval, now); p != nil {
				out = append(out, p)
			}
			return true
		})
	}
	return out
}

func (r *Responder) retransmit(seq uint16, minInterval time.Duration, now time.Time) *rtp.Packet {
	e := r.hist.lookup(seq)
	if e == nil {
		return nil
	}
	if r.cfg.MaxAge > 0 && now.Sub(e.sent) > r.cfg.MaxAge {
		return nil
	}
	if !e.lastRT.IsZero() && now.Sub(e.lastRT) < minInterval {
		return nil
	}
	e.lastRT = now
	if r.cfg.RTX == nil {
		return e.pkt.Clone()
	}
	out := EncapsulateRTX(&e.pkt, r.cfg.RTX.SSRC, r.cfg.RTX.PayloadType, r.rtxSeq)
	r.rtxSeq++
	return out
}

// EncapsulateRTX wraps orig into an RTX packet with the given SSRC, payload
// type and sequence number. The original sequence number is prepended to the
// payload. Header extensions and padding are not carried over.
func EncapsulateRTX(orig *rtp.Packet, ssrc uint32, pt uint8, seq uint16) *rtp.Packet {
	payload := make([]byte, 2+len(orig.Payload))
	binary.BigEndian.PutUint16(payload, orig.SequenceNumber)
	copy(payload[2:], orig.Payload)
	return &rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			Marker:         orig.Marker,
			PayloadType:    pt,
			SequenceNumber: seq,
			Timestamp:      orig.Timestamp,
			SSRC:           ssrc,
			CSRC:           append([]uint32(nil), orig.CSRC...),
		},
		Payload: payload,
	}
}

// ErrShortRTX is returned for an RTX packet without the original sequence number.
var ErrShortRTX = errors.New("nack: rtx payload shorter than 2 bytes")

// DecapsulateRTX restores the original packet from an RTX packet. The caller
// supplies the SSRC and payload type of the associated media stream. The
// payload is copied and header extensions of the RTX packet are kept.
func DecapsulateRTX(rtx *rtp.Packet, ssrc uint32, pt uint8) (*rtp.Packet, error) {
	if len(rtx.Payload) < 2 {
		return nil, ErrShortRTX
	}
	h := rtx.Header.Clone()
	h.SSRC = ssrc
	h.PayloadType = pt
	h.SequenceNumber = binary.BigEndian.Uint16(rtx.Payload)
	return &rtp.Packet{
		Header:  h,
		Payload: append([]byte(nil), rtx.Payload[2:]...),
	}, nil
}
