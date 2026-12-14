package feedback

import (
	"math"

	"github.com/pion/rtcp"
)

const (
	// refUnit is the resolution of the reference time field in microseconds.
	refUnit = 64000
	// deltaUnit is the resolution of receive deltas in microseconds.
	deltaUnit = rtcp.TypeTCCDeltaScaleFactor
	// fixedSize is the size of the RTCP header and the fixed fields before the chunks.
	fixedSize = 20
	// minReportSize fits one status chunk and a two-byte receive delta.
	minReportSize = fixedSize + 2 + 2
	// maxStatuses bounds the packet status count of one report.
	maxStatuses = 8192
)

// buildTransportCC builds one report starting at base and returns the number of
// records it covers. recs is sorted by seq without duplicates. A leading gap
// that exceeds the status budget is skipped.
func (r *Recorder) buildTransportCC(base int64, recs []record) (*rtcp.TransportLayerCC, int) {
	if recs[0].seq-base >= maxStatuses {
		base = recs[0].seq
	}
	// RTCP packets are padded to a multiple of four bytes.
	budget := r.cfg.MaxSize &^ 3
	refMicro := floorDiv(recs[0].at.UnixMicro(), refUnit) * refUnit
	var (
		syms   []uint16
		deltas []int64
		prev   int64
		size   = fixedSize
		// dense estimates the status symbols that need chunk space, a long loss fits one chunk.
		dense int
	)
	for i, rec := range recs {
		gap := int(rec.seq - base - int64(len(syms)))
		tick := floorDiv(rec.at.UnixMicro()-refMicro+deltaUnit/2, deltaUnit)
		d := tick - prev
		dsz := 1
		if d < 0 || d > math.MaxUint8 {
			dsz = 2
		}
		estimatedSize := size + 2*((dense+min(gap, 7)+1+6)/7) + dsz
		if i > 0 && (len(syms)+gap+1 > maxStatuses || d < math.MinInt16 || d > math.MaxInt16 ||
			estimatedSize > budget) {
			break
		}
		for range gap {
			syms = append(syms, rtcp.TypeTCCPacketNotReceived)
		}
		sym := rtcp.TypeTCCPacketReceivedSmallDelta
		if dsz == 2 {
			sym = rtcp.TypeTCCPacketReceivedLargeDelta
		}
		syms = append(syms, sym)
		deltas = append(deltas, d)
		dense += min(gap, 7) + 1
		size += dsz
		prev = tick
	}

	used := len(deltas)
	chunks := encodeChunks(syms)
	raw := size + 2*len(chunks)
	// The estimate can miss chunk boundaries. Trim arrivals until the encoded
	// report fits. If the first arrival does not fit, report its leading losses.
	for raw > budget {
		size--
		if syms[len(syms)-1] == rtcp.TypeTCCPacketReceivedLargeDelta {
			size--
		}
		used--
		deltas = deltas[:used]
		if used == 0 {
			syms = syms[:int(recs[0].seq-base)]
		} else {
			syms = syms[:int(recs[used-1].seq-base)+1]
		}
		chunks = encodeChunks(syms)
		raw = size + 2*len(chunks)
	}

	pkt := &rtcp.TransportLayerCC{
		SenderSSRC:         r.cfg.SenderSSRC,
		MediaSSRC:          recs[max(used-1, 0)].ssrc,
		BaseSequenceNumber: uint16(base),
		PacketStatusCount:  uint16(len(syms)),
		ReferenceTime:      uint32(floorDiv(refMicro, refUnit)) & 0xffffff,
		FbPktCount:         r.fbCount,
		PacketChunks:       chunks,
	}
	r.fbCount++
	n := 0
	for _, s := range syms {
		if s == rtcp.TypeTCCPacketNotReceived {
			continue
		}
		pkt.RecvDeltas = append(pkt.RecvDeltas, &rtcp.RecvDelta{Type: s, Delta: deltas[n] * deltaUnit})
		n++
	}
	total := pkt.MarshalSize()
	pkt.Header = rtcp.Header{
		Padding: total != raw,
		Count:   rtcp.FormatTCC,
		Type:    rtcp.TypeTransportSpecificFeedback,
		Length:  uint16(total/4 - 1),
	}
	return pkt, used
}

// encodeChunks packs syms into run-length and status vector chunks, taking at
// each position the chunk that covers the most symbols.
func encodeChunks(syms []uint16) []rtcp.PacketStatusChunk {
	var out []rtcp.PacketStatusChunk
	for i := 0; i < len(syms); {
		run := 1
		for i+run < len(syms) && syms[i+run] == syms[i] && run < 1<<13-1 {
			run++
		}
		oneBit := 0
		for oneBit < 14 && i+oneBit < len(syms) && syms[i+oneBit] != rtcp.TypeTCCPacketReceivedLargeDelta {
			oneBit++
		}
		switch {
		case run >= oneBit && run >= min(7, len(syms)-i):
			out = append(out, &rtcp.RunLengthChunk{Type: rtcp.TypeTCCRunLengthChunk, PacketStatusSymbol: syms[i], RunLength: uint16(run)})
			i += run
		case oneBit == 14 || (oneBit > 7 && i+oneBit == len(syms)):
			out = append(out, vectorChunk(syms[i:i+oneBit], rtcp.TypeTCCSymbolSizeOneBit, 14))
			i += oneBit
		default:
			n := min(7, len(syms)-i)
			out = append(out, vectorChunk(syms[i:i+n], rtcp.TypeTCCSymbolSizeTwoBit, 7))
			i += n
		}
	}
	return out
}

func vectorChunk(syms []uint16, size uint16, capacity int) *rtcp.StatusVectorChunk {
	list := make([]uint16, capacity)
	copy(list, syms)
	return &rtcp.StatusVectorChunk{Type: rtcp.TypeTCCStatusVectorChunk, SymbolSize: size, SymbolList: list}
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}
