package nack

import (
	"slices"
	"time"

	"github.com/pion/rtcp"
)

// GeneratorConfig configures a Generator.
type GeneratorConfig struct {
	// SenderSSRC is the SSRC of the feedback sender.
	SenderSSRC uint32
	// MediaSSRC is the SSRC of the stream being protected.
	MediaSSRC uint32
	// MaxRetries is the number of NACKs sent per packet, default 10.
	MaxRetries int
	// MinInterval is the minimum spacing between NACKs for one packet, default
	// 20ms. SetRTT can raise it.
	MinInterval time.Duration
	// ReorderDelay is how long a gap waits before its first NACK, default 0.
	ReorderDelay time.Duration
	// Window is the largest sequence distance tracked behind the newest packet,
	// default 1000. Older gaps are given up on and a larger forward jump resets
	// the state.
	Window int
}

type missing struct {
	firstSeen time.Time
	lastSent  time.Time
	tries     int
}

// Generator tracks the sequence numbers of one received stream and builds
// NACKs for gaps. It is not safe for concurrent use.
type Generator struct {
	cfg     GeneratorConfig
	rtt     time.Duration
	highest uint16
	started bool
	missing map[uint16]*missing
}

// NewGenerator returns a Generator for cfg.MediaSSRC.
func NewGenerator(cfg GeneratorConfig) *Generator {
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 10
	}
	if cfg.MinInterval <= 0 {
		cfg.MinInterval = 20 * time.Millisecond
	}
	if cfg.Window <= 0 {
		cfg.Window = 1000
	}
	if cfg.Window > maxHistorySize-1 {
		cfg.Window = maxHistorySize - 1
	}
	return &Generator{cfg: cfg, missing: map[uint16]*missing{}}
}

// SetRTT sets the round trip time. The spacing between NACKs for one packet is
// the larger of MinInterval and rtt.
func (g *Generator) SetRTT(rtt time.Duration) { g.rtt = rtt }

func (g *Generator) interval() time.Duration { return max(g.cfg.MinInterval, g.rtt) }

// OnPacket records a received media or recovered RTX packet. It reports false
// for a duplicate or a packet too old to track.
func (g *Generator) OnPacket(seq uint16, now time.Time) bool {
	if !g.started {
		g.started = true
		g.highest = seq
		return true
	}
	diff := seq - g.highest
	switch {
	case diff == 0:
		return false
	case diff < 1<<15:
		if int(diff) > g.cfg.Window {
			clear(g.missing)
			g.highest = seq
			return true
		}
		for s := g.highest + 1; s != seq; s++ {
			g.missing[s] = &missing{firstSeen: now}
		}
		g.highest = seq
		for s := range g.missing {
			if int(g.highest-s) > g.cfg.Window {
				delete(g.missing, s)
			}
		}
		return true
	default:
		if _, ok := g.missing[seq]; !ok {
			return false
		}
		delete(g.missing, seq)
		return true
	}
}

// Missing returns the number of sequence numbers still being tracked.
func (g *Generator) Missing() int { return len(g.missing) }

func (g *Generator) due(m *missing) time.Time {
	if m.tries == 0 {
		return m.firstSeen.Add(g.cfg.ReorderDelay)
	}
	return m.lastSent.Add(g.interval())
}

// Next returns the time the next NACK is due, or false if nothing is pending.
func (g *Generator) Next() (time.Time, bool) {
	var next time.Time
	found := false
	for _, m := range g.missing {
		if m.tries >= g.cfg.MaxRetries {
			continue
		}
		if d := g.due(m); !found || d.Before(next) {
			next, found = d, true
		}
	}
	return next, found
}

// Generate returns a NACK for all gaps that are due at now, or nil. Gaps that
// reached MaxRetries are dropped.
func (g *Generator) Generate(now time.Time) *rtcp.TransportLayerNack {
	var seqs []uint16
	for s, m := range g.missing {
		if m.tries >= g.cfg.MaxRetries {
			delete(g.missing, s)
			continue
		}
		if !g.due(m).After(now) {
			seqs = append(seqs, s)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	slices.SortFunc(seqs, func(a, b uint16) int { return int(g.highest-b) - int(g.highest-a) })
	for _, s := range seqs {
		m := g.missing[s]
		m.tries++
		m.lastSent = now
	}
	return &rtcp.TransportLayerNack{
		SenderSSRC: g.cfg.SenderSSRC,
		MediaSSRC:  g.cfg.MediaSSRC,
		Nacks:      rtcp.NackPairsFromSequenceNumbers(seqs),
	}
}
