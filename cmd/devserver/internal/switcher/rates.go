package switcher

import (
	"sync"
	"time"
)

const rateBuckets = 10

// Rates estimates the bitrate of each layer over a sliding window from observed packets.
// A Rates is safe for concurrent use.
type Rates struct {
	bucket time.Duration

	mu     sync.Mutex
	layers map[string]*rateWindow
}

type rateWindow struct {
	bytes [rateBuckets]int
	index [rateBuckets]int64 // bucket number stored in each slot
	first int64              // bucket number of the first sample
	last  time.Time
}

// NewRates returns an estimator averaging over window, which is split into ten buckets.
func NewRates(window time.Duration) *Rates {
	b := window / rateBuckets
	if b <= 0 {
		b = time.Millisecond
	}
	return &Rates{bucket: b, layers: map[string]*rateWindow{}}
}

// Add records a packet of size bytes seen on layer rid at now.
func (r *Rates) Add(rid string, size int, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := now.UnixNano() / int64(r.bucket)
	w := r.layers[rid]
	if w == nil {
		w = &rateWindow{first: n}
		for i := range w.index {
			w.index[i] = -1
		}
		r.layers[rid] = w
	}
	slot := n % rateBuckets
	if w.index[slot] != n {
		w.index[slot], w.bytes[slot] = n, 0
	}
	w.bytes[slot] += size
	if now.After(w.last) {
		w.last = now
	}
}

// LastPacket returns the latest arrival time for rid, or the zero time if unseen.
func (r *Rates) LastPacket(rid string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.layers[rid]; w != nil {
		return w.last
	}
	return time.Time{}
}

// Bitrate returns the layer's bitrate in bit/s at now, or 0 if nothing was seen in the window.
func (r *Rates) Bitrate(rid string, now time.Time) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.layers[rid]
	if w == nil {
		return 0
	}
	n := now.UnixNano() / int64(r.bucket)
	total := 0
	for i := range w.bytes {
		if w.index[i] > n-rateBuckets && w.index[i] <= n {
			total += w.bytes[i]
		}
	}
	if total == 0 {
		return 0
	}
	span := min(n-w.first+1, rateBuckets)
	return uint64(total) * 8 * uint64(time.Second) / (uint64(span) * uint64(r.bucket))
}
