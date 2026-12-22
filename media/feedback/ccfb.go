package feedback

import (
	"slices"
	"time"

	"github.com/pion/rtcp"
)

const (
	// ccfbFixedSize is the size of the RTCP header, the sender SSRC and the report timestamp.
	ccfbFixedSize = 12
	// ccfbBlockSize is the size of a report block without its metric blocks.
	ccfbBlockSize = 8
	// maxMetrics is the largest number of metric blocks in a report block.
	maxMetrics = 16384
	// maxCCFBLoss is the longest run of lost packets that is reported. Longer ones are skipped.
	maxCCFBLoss = 1024
	// maxArrivalOffset stands for all arrival time offsets that do not fit the field.
	maxArrivalOffset = 0x1FFE
	// ntpEpochOffset is the number of seconds from the NTP to the Unix epoch.
	ntpEpochOffset = 2208988800
)

// ccfbBuilder packs report blocks into RFC 8888 reports of at most budget bytes.
type ccfbBuilder struct {
	sender uint32
	budget int
	// now is the report time, no arrival is later.
	now time.Time

	out []*rtcp.CCFeedbackReport
}

// add reports the sequence numbers of ssrc from base to the last record. recs
// is sorted by seq without duplicates and not empty.
func (b *ccfbBuilder) add(ssrc uint32, base int64, recs []record) {
	var metrics []rtcp.CCFeedbackMetricBlock
	begin := base
	for _, rec := range recs {
		gap := rec.seq - begin - int64(len(metrics))
		if gap > maxCCFBLoss {
			b.block(ssrc, uint16(begin), metrics)
			begin, metrics, gap = rec.seq, nil, 0
		}
		metrics = append(metrics, make([]rtcp.CCFeedbackMetricBlock, gap)...)
		metrics = append(metrics, rtcp.CCFeedbackMetricBlock{
			Received:          true,
			ECN:               rtcp.ECN(rec.ecn),
			ArrivalTimeOffset: arrivalOffset(b.now.Sub(rec.at)),
		})
	}
	b.block(ssrc, uint16(begin), metrics)
}

// block appends a report block, split over several reports if it does not fit.
// A report has at most one block per SSRC.
func (b *ccfbBuilder) block(ssrc uint32, begin uint16, metrics []rtcp.CCFeedbackMetricBlock) {
	for len(metrics) > 0 {
		var pkt *rtcp.CCFeedbackReport
		room := 0
		if len(b.out) > 0 {
			pkt = b.out[len(b.out)-1]
			room = (b.budget - pkt.MarshalSize() - ccfbBlockSize) / 2
		}
		if room <= 0 || slices.ContainsFunc(pkt.ReportBlocks, func(o rtcp.CCFeedbackReportBlock) bool { return o.MediaSSRC == ssrc }) {
			pkt = &rtcp.CCFeedbackReport{SenderSSRC: b.sender, ReportTimestamp: reportTimestamp(b.now)}
			b.out = append(b.out, pkt)
			room = (b.budget - ccfbFixedSize - ccfbBlockSize) / 2
		}
		n := min(len(metrics), room, maxMetrics)
		pkt.ReportBlocks = append(pkt.ReportBlocks, rtcp.CCFeedbackReportBlock{MediaSSRC: ssrc, BeginSequence: begin, MetricBlocks: metrics[:n]})
		begin += uint16(n)
		metrics = metrics[n:]
	}
}

func (b *ccfbBuilder) packets() []rtcp.Packet {
	var out []rtcp.Packet
	for _, p := range b.out {
		out = append(out, p)
	}
	return out
}

// reportTimestamp returns the middle 32 bits of the NTP timestamp of t.
func reportTimestamp(t time.Time) uint32 {
	return uint32(t.Unix()+ntpEpochOffset)<<16 | uint32(int64(t.Nanosecond())<<16/int64(time.Second))
}

// arrivalOffset returns d in units of 1/1024 s, rounded to the nearest.
func arrivalOffset(d time.Duration) uint16 {
	if d >= maxArrivalOffset*time.Second/1024 {
		return maxArrivalOffset
	}
	return uint16((int64(d)*1024 + int64(time.Second)/2) / int64(time.Second))
}
