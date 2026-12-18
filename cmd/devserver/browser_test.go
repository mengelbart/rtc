package main

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mengelbart/rtc/transport"
)

var browsers = flag.String("browsers", "", "comma-separated browsers for TestBrowserBandwidthLimit: chrome, firefox")

const (
	// browserCap is the capacity towards the subscriber while it is limited, in bit/s.
	browserCap = 320_000
	// relayQueue is the longest time a packet waits in the relay.
	relayQueue = 200 * time.Millisecond
	// relayDelay is the one-way delay towards the subscriber.
	relayDelay = 10 * time.Millisecond
)

// udpRelay forwards datagrams between clients and a server, with a limited capacity towards the clients.
type udpRelay struct {
	conn   *net.UDPConn
	server *net.UDPAddr
	// rate is the capacity towards the clients in bit/s, 0 is unlimited.
	rate    atomic.Int64
	dropped atomic.Int64

	mu  sync.Mutex
	ups map[string]*net.UDPConn
	// free is when the link finishes the latest accepted packet.
	free time.Time
	down chan relayed
}

type relayed struct {
	at   time.Time
	data []byte
	to   *net.UDPAddr
}

// hostIP returns an IPv4 address of the host that browsers gather candidates on.
func hostIP() net.IP {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return n.IP
		}
	}
	return net.IPv4(127, 0, 0, 1)
}

func newUDPRelay(t *testing.T, server net.Addr) *udpRelay {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: hostIP()})
	if err != nil {
		t.Fatal(err)
	}
	r := &udpRelay{conn: conn, server: server.(*net.UDPAddr), ups: map[string]*net.UDPConn{}, down: make(chan relayed, 1<<14)}
	ctx, cancel := context.WithCancel(context.Background())
	go r.up()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case p := <-r.down:
				time.Sleep(time.Until(p.at))
				_, _ = conn.WriteToUDP(p.data, p.to)
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = conn.Close()
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, c := range r.ups {
			_ = c.Close()
		}
	})
	return r
}

// up forwards client packets, each client address through its own socket.
func (r *udpRelay) up() {
	buf := make([]byte, 2048)
	for {
		n, from, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		r.mu.Lock()
		c := r.ups[from.String()]
		if c == nil {
			if c, err = net.DialUDP("udp4", nil, r.server); err != nil {
				r.mu.Unlock()
				return
			}
			r.ups[from.String()] = c
			go r.receive(c, from)
		}
		r.mu.Unlock()
		_, _ = c.Write(buf[:n])
	}
}

// receive queues server packets towards client.
func (r *udpRelay) receive(c *net.UDPConn, client *net.UDPAddr) {
	buf := make([]byte, 2048)
	for {
		n, err := c.Read(buf)
		if err != nil {
			return
		}
		now := time.Now()
		r.mu.Lock()
		if r.free.Before(now) {
			r.free = now
		}
		if rate := r.rate.Load(); rate > 0 {
			if r.free.Sub(now) > relayQueue {
				r.dropped.Add(1)
				r.mu.Unlock()
				continue
			}
			r.free = r.free.Add(time.Duration(int64(n) * 8 * int64(time.Second) / rate))
		}
		r.down <- relayed{r.free.Add(relayDelay), append([]byte(nil), buf[:n]...), client}
		r.mu.Unlock()
	}
}

// relayHandler points the subscriber connection of peers that connect while enabled at a relay.
type relayHandler struct {
	Handler
	enabled          atomic.Bool
	server, relay    string
	mu               sync.Mutex
	relayedPeersByID map[string]Peer
}

type relayPeer struct {
	Peer
	h *relayHandler
}

func (p relayPeer) Send(m Message) error {
	if m.Type == TypeSubscribeOffer {
		m.SDP = strings.ReplaceAll(m.SDP, p.h.server, p.h.relay)
	}
	if m.Type == TypeCandidate && m.Target == TargetSubscribe && m.Candidate != nil {
		c := *m.Candidate
		c.Candidate = strings.ReplaceAll(c.Candidate, p.h.server, p.h.relay)
		m.Candidate = &c
	}
	return p.Peer.Send(m)
}

func (h *relayHandler) peer(p Peer) Peer {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r, ok := h.relayedPeersByID[p.ID()]; ok {
		return r
	}
	return p
}

func (h *relayHandler) Connect(p Peer) {
	if h.enabled.Load() {
		h.mu.Lock()
		h.relayedPeersByID[p.ID()] = relayPeer{p, h}
		h.mu.Unlock()
	}
	h.Handler.Connect(h.peer(p))
}

func (h *relayHandler) Handle(p Peer, m Message) error { return h.Handler.Handle(h.peer(p), m) }
func (h *relayHandler) Disconnect(p Peer)              { h.Handler.Disconnect(h.peer(p)) }

// layerLog is a slog handler that passes simulcast layer switches to onSwitch and the rest to Handler.
type layerLog struct {
	slog.Handler
	onSwitch func(rid string)
}

func (l layerLog) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelInfo }

func (l layerLog) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "layer switch" {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "rid" && a.Value.String() != "" {
				l.onSwitch(a.Value.String())
			}
			return true
		})
	}
	if !l.Handler.Enabled(ctx, r.Level) {
		return nil
	}
	return l.Handler.Handle(ctx, r)
}

func (l layerLog) WithAttrs(as []slog.Attr) slog.Handler {
	return layerLog{l.Handler.WithAttrs(as), l.onSwitch}
}

// publishJS publishes the fake camera.
const publishJS = `
	for (let i = 0; ws.readyState !== WebSocket.OPEN; i++) {
		if (i > 100) throw new Error('websocket not open');
		await new Promise((r) => setTimeout(r, 50));
	}
	$('simulcast').checked = %t;
	await $('start').onclick();
	if (!localStream) throw new Error($('log').textContent);
	await $('publish').onclick();`

// sampleJS records the received video every 100 ms.
const sampleJS = `
	window.samples = [];
	setInterval(async () => {
		if (!sub) return;
		for (const s of (await sub.getStats()).values()) {
			if (s.type === 'inbound-rtp' && s.kind === 'video') {
				samples.push({ at: Date.now(), frames: s.framesDecoded || 0, height: s.frameHeight || 0, freezes: s.freezeCount || 0,
					frozen: s.totalFreezesDuration || 0, plis: s.pliCount || 0, nacks: s.nackCount || 0, lost: s.packetsLost || 0, bytes: s.bytesReceived || 0 });
			}
		}
	}, 100);`

type videoSample struct {
	At, Frames, Height, Freezes, PLIs, NACKs, Lost, Bytes int64
	Frozen                                                float64
}

// phase returns the samples between two times.
func phase(all []videoSample, from, to time.Time) []videoSample {
	var out []videoSample
	for _, s := range all {
		if s.At >= from.UnixMilli() && s.At < to.UnixMilli() {
			out = append(out, s)
		}
	}
	return out
}

// longestGap returns the longest time between two samples with new frames.
func longestGap(ss []videoSample) time.Duration {
	var longest int64
	last := 0
	for i := range ss {
		longest = max(longest, ss[i].At-ss[last].At)
		if ss[i].Frames != ss[last].Frames {
			last = i
		}
	}
	return time.Duration(longest) * time.Millisecond
}

func summary(ss []videoSample) string {
	if len(ss) < 2 {
		return "no samples"
	}
	a, b := ss[0], ss[len(ss)-1]
	d := float64(b.At-a.At) / 1000
	return fmt.Sprintf("%.0f s, %.1f fps, %.0f kbit/s, height %d to %d, longest gap %v, %d freezes of %.1f s, %d PLI, %d NACK, %d lost",
		d, float64(b.Frames-a.Frames)/d, float64(b.Bytes-a.Bytes)*8/1000/d, a.Height, b.Height, longestGap(ss),
		b.Freezes-a.Freezes, b.Frozen-a.Frozen, b.PLIs-a.PLIs, b.NACKs-a.NACKs, b.Lost-a.Lost)
}

// TestBrowserBandwidthLimit checks in real browsers that a subscriber behind a bandwidth limit is
// switched to a lower layer, keeps playing, and returns to the highest layer after the limit.
func TestBrowserBandwidthLimit(t *testing.T) {
	if *browsers == "" {
		t.Skip("needs -browsers")
	}
	for _, name := range strings.Split(*browsers, ",") {
		open := map[string]func(*testing.T, string) *browserPage{"chrome": openChrome, "firefox": openFirefox}[name]
		if open == nil {
			t.Fatalf("unknown browser %q", name)
		}
		t.Run(name, func(t *testing.T) { testBandwidthLimit(t, open) })
	}
}

func testBandwidthLimit(t *testing.T, open func(*testing.T, string) *browserPage) {
	mux, err := transport.ListenMux(net.JoinHostPort(hostIP().String(), "0"), transport.MuxConfig{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	cert, err := transport.GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	var layer atomic.Value
	layer.Store("")
	log := slog.New(layerLog{slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}), func(rid string) {
		layer.Store(rid)
		t.Logf("%5.1f s: layer %s", time.Since(start).Seconds(), rid)
	}})
	relay := newUDPRelay(t, mux.LocalAddr())
	port := func(a net.Addr) string { return fmt.Sprintf(" %d typ host", a.(*net.UDPAddr).Port) }
	h := &relayHandler{
		Handler:          newSFU(log, newTransport(transport.Config{Mux: mux, Certificate: cert, IncludeLoopback: true}), newGCC),
		server:           port(mux.LocalAddr()),
		relay:            port(relay.conn.LocalAddr()),
		relayedPeersByID: map[string]Peer{},
	}
	srv := httptest.NewServer(newMux(http.FS(os.DirFS("static").(fs.FS)), h, log))
	t.Cleanup(srv.Close)

	waitLayer := func(rid string, timeout time.Duration) bool {
		for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if layer.Load() == rid {
				return true
			}
		}
		return false
	}

	publisher := open(t, srv.URL)
	publisher.eval(t, fmt.Sprintf(publishJS, true), nil)
	h.enabled.Store(true)
	subscriber := open(t, srv.URL)
	subscriber.eval(t, sampleJS, nil)
	subscriber.eval(t, fmt.Sprintf(publishJS, false), nil)
	pageLog := func() string {
		var s string
		subscriber.eval(t, "return $('log').textContent", &s)
		return s
	}

	if !waitLayer("f", time.Minute) {
		t.Fatalf("highest layer not reached before the limit\n%s", pageLog())
	}
	time.Sleep(10 * time.Second)
	limited := time.Now()
	t.Logf("%5.1f s: limit to %d bit/s", time.Since(start).Seconds(), browserCap)
	relay.rate.Store(browserCap)
	time.Sleep(30 * time.Second)
	atEnd := layer.Load()
	lifted := time.Now()
	t.Logf("%5.1f s: no limit, relay dropped %d packets", time.Since(start).Seconds(), relay.dropped.Load())
	relay.rate.Store(0)
	recovered := waitLayer("f", time.Minute)
	time.Sleep(5 * time.Second)

	var samples []videoSample
	subscriber.eval(t, "return samples", &samples)
	end := time.Now()
	settled := limited.Add(10 * time.Second)
	t.Logf("before the limit:  %s", summary(phase(samples, limited.Add(-10*time.Second), limited)))
	t.Logf("limit, first 10 s: %s", summary(phase(samples, limited, settled)))
	t.Logf("limit, after 10 s: %s", summary(phase(samples, settled, lifted)))
	t.Logf("after the limit:   %s", summary(phase(samples, lifted, end)))

	if atEnd != "q" {
		t.Errorf("layer %v at the end of the limit, want q", atEnd)
	}
	if !recovered {
		t.Error("highest layer not reached after the limit")
	}
	for _, p := range []struct {
		name     string
		from, to time.Time
		limit    time.Duration
	}{
		{"switching down", limited, settled, 2 * time.Second},
		{"limited", settled, lifted, time.Second},
		{"recovering", lifted, end, time.Second},
	} {
		ss := phase(samples, p.from, p.to)
		if len(ss) < 2 || ss[0].Frames == ss[len(ss)-1].Frames {
			t.Errorf("%s: no video", p.name)
		} else if g := longestGap(ss); g > p.limit {
			t.Errorf("%s: no frame decoded for %v, want at most %v", p.name, g, p.limit)
		}
	}
}
