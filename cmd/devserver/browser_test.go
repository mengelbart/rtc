package main

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mengelbart/rtc/transport"
)

var browsers = flag.String("browsers", "", "comma-separated browsers for the browser tests: chrome, firefox")

// browserCap is the capacity towards the subscriber in TestBrowserBandwidthLimit while it is limited, in bit/s.
const browserCap = 320_000

// minLayerShare is the share of time that TestBrowserWAN requires on a suitable layer or a higher one.
const minLayerShare = 0.9

// link describes the path a udpRelay emulates.
type link struct {
	// rate is the capacity towards the clients in bit/s, 0 is unlimited.
	rate int64
	// rtt is the round-trip time without queueing. The relay adds all of it towards the clients.
	rtt time.Duration
	// queue is the longest time a packet waits for the capacity.
	queue time.Duration
}

// wanProfiles are the paths of TestBrowserWAN. 600 kbit/s is below the highest layer of Chrome's fake
// camera, 2 Mbit/s is above all layers.
var wanProfiles = []struct {
	name string
	link link
}{
	{"dsl", link{rate: 600_000, rtt: 30 * time.Millisecond, queue: 100 * time.Millisecond}},
	{"bufferbloat", link{rate: 600_000, rtt: 50 * time.Millisecond, queue: 500 * time.Millisecond}},
	{"shallow-queue", link{rate: 600_000, rtt: 50 * time.Millisecond, queue: 30 * time.Millisecond}},
	{"intercontinental", link{rate: 2_000_000, rtt: 150 * time.Millisecond, queue: 200 * time.Millisecond}},
}

// udpRelay forwards datagrams between clients and a server over an emulated link towards the clients.
type udpRelay struct {
	conn   *net.UDPConn
	server *net.UDPAddr
	link   link
	// rate is the current capacity towards the clients, it starts as link.rate.
	rate    atomic.Int64
	dropped atomic.Int64

	mu  sync.Mutex
	ups map[string]*net.UDPConn
	// free is when the link finishes the latest accepted packet.
	free time.Time
	down chan relayed
	log  []relayedPacket
}

// relayedPacket records one packet towards a client, wait is the time it queued for the capacity.
type relayedPacket struct {
	at   time.Time
	size int
	wait time.Duration
}

// usage returns the rate in bit/s and the median and 95th percentile queueing delay between two times.
func (r *udpRelay) usage(from, to time.Time) (rate float64, p50, p95 time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var size int
	var waits []time.Duration
	for _, p := range r.log {
		if !p.at.Before(from) && p.at.Before(to) {
			size += p.size
			waits = append(waits, p.wait)
		}
	}
	if len(waits) == 0 {
		return 0, 0, 0
	}
	slices.Sort(waits)
	return float64(size) * 8 / to.Sub(from).Seconds(), waits[len(waits)/2], waits[len(waits)*95/100]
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

func newUDPRelay(t *testing.T, server net.Addr, l link) *udpRelay {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: hostIP()})
	if err != nil {
		t.Fatal(err)
	}
	r := &udpRelay{conn: conn, server: server.(*net.UDPAddr), link: l, ups: map[string]*net.UDPConn{}, down: make(chan relayed, 1<<14)}
	r.rate.Store(l.rate)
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
		wait := r.free.Sub(now)
		if rate := r.rate.Load(); rate > 0 {
			if r.free.Sub(now) > r.link.queue {
				r.dropped.Add(1)
				r.mu.Unlock()
				continue
			}
			r.free = r.free.Add(time.Duration(int64(n) * 8 * int64(time.Second) / rate))
		}
		r.log = append(r.log, relayedPacket{now, n, wait})
		r.down <- relayed{r.free.Add(r.link.rtt), append([]byte(nil), buf[:n]...), client}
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

// layerBytesJS returns the bytes the publisher sent on each simulcast layer.
const layerBytesJS = `
	const sent = {};
	for (const s of (await pub.getStats()).values()) {
		if (s.type === 'outbound-rtp' && s.kind === 'video' && s.rid) sent[s.rid] = s.bytesSent;
	}
	return sent;`

// forEachBrowser runs f as a subtest for each browser in -browsers.
func forEachBrowser(t *testing.T, f func(*testing.T, func(*testing.T, string) *browserPage)) {
	if *browsers == "" {
		t.Skip("needs -browsers")
	}
	for _, name := range strings.Split(*browsers, ",") {
		open := map[string]func(*testing.T, string) *browserPage{"chrome": openChrome, "firefox": openFirefox}[name]
		if open == nil {
			t.Fatalf("unknown browser %q", name)
		}
		t.Run(name, func(t *testing.T) { f(t, open) })
	}
}

// browserSession is a simulcast publisher and a subscriber behind a relay, each in its own browser.
type browserSession struct {
	relay                 *udpRelay
	publisher, subscriber *browserPage
	start                 time.Time
	// layer is the RID of the layer sent to the subscriber.
	layer atomic.Value

	mu       sync.Mutex
	switches []layerSwitch
}

// layerSwitch records a switch of the subscriber to the layer rid.
type layerSwitch struct {
	at  time.Time
	rid string
}

// layerTimes returns how long each layer was sent between two times and the number of switches in between.
func layerTimes(all []layerSwitch, from, to time.Time) (times map[string]time.Duration, switches int) {
	times = map[string]time.Duration{}
	for i, s := range all {
		start, end := s.at, to
		if i+1 < len(all) && all[i+1].at.Before(to) {
			end = all[i+1].at
		}
		if start.Before(from) {
			start = from
		} else if start.Before(to) {
			switches++
		}
		if end.After(start) {
			times[s.rid] += end.Sub(start)
		}
	}
	return times, switches
}

func startBrowserSession(t *testing.T, open func(*testing.T, string) *browserPage, l link) *browserSession {
	t.Helper()
	mux, err := transport.ListenMux(net.JoinHostPort(hostIP().String(), "0"), transport.MuxConfig{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	cert, err := transport.GenerateCertificate()
	if err != nil {
		t.Fatal(err)
	}

	b := &browserSession{relay: newUDPRelay(t, mux.LocalAddr(), l), start: time.Now()}
	b.layer.Store("")
	log := slog.New(layerLog{slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}), func(rid string) {
		b.mu.Lock()
		b.switches = append(b.switches, layerSwitch{time.Now(), rid})
		b.mu.Unlock()
		b.layer.Store(rid)
		t.Logf("%5.1f s: layer %s", time.Since(b.start).Seconds(), rid)
	}})
	port := func(a net.Addr) string { return fmt.Sprintf(" %d typ host", a.(*net.UDPAddr).Port) }
	h := &relayHandler{
		Handler:          newSFU(log, newTransport(transport.Config{Mux: mux, Certificate: cert, IncludeLoopback: true}), newGCC),
		server:           port(mux.LocalAddr()),
		relay:            port(b.relay.conn.LocalAddr()),
		relayedPeersByID: map[string]Peer{},
	}
	srv := httptest.NewServer(newMux(http.FS(os.DirFS("static").(fs.FS)), h, log))
	t.Cleanup(srv.Close)

	b.publisher = open(t, srv.URL)
	b.publisher.eval(t, fmt.Sprintf(publishJS, true), nil)
	h.enabled.Store(true)
	b.subscriber = open(t, srv.URL)
	b.subscriber.eval(t, sampleJS, nil)
	b.subscriber.eval(t, fmt.Sprintf(publishJS, false), nil)
	return b
}

func (b *browserSession) waitLayer(rid string, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if b.layer.Load() == rid {
			return true
		}
	}
	return false
}

// logFeedback logs the congestion control feedback that each connection to the server negotiated.
func (b *browserSession) logFeedback(t *testing.T) {
	t.Helper()
	const js = `return %s.sdp.includes('ack ccfb') ? 'CCFB' : 'transport-cc'`
	var pub, sub string
	b.publisher.eval(t, fmt.Sprintf(js, "pub.remoteDescription"), &pub)
	b.subscriber.eval(t, fmt.Sprintf(js, "sub.localDescription"), &sub)
	t.Logf("feedback: publisher %s, subscriber %s", pub, sub)
}

// pageLog returns the log of the subscriber page.
func (b *browserSession) pageLog(t *testing.T) string {
	t.Helper()
	var s string
	b.subscriber.eval(t, "return $('log').textContent", &s)
	return s
}

func (b *browserSession) samples(t *testing.T) []videoSample {
	t.Helper()
	var samples []videoSample
	b.subscriber.eval(t, "return samples", &samples)
	return samples
}

// TestBrowserBandwidthLimit checks in real browsers that a subscriber behind a bandwidth limit is
// switched to a lower layer, keeps playing, and returns to the highest layer after the limit.
func TestBrowserBandwidthLimit(t *testing.T) { forEachBrowser(t, testBandwidthLimit) }

func testBandwidthLimit(t *testing.T, open func(*testing.T, string) *browserPage) {
	b := startBrowserSession(t, open, link{rtt: 10 * time.Millisecond, queue: 200 * time.Millisecond})
	relay, start := b.relay, b.start
	if !b.waitLayer("f", time.Minute) {
		t.Fatalf("highest layer not reached before the limit\n%s", b.pageLog(t))
	}
	b.logFeedback(t)
	time.Sleep(10 * time.Second)
	limited := time.Now()
	t.Logf("%5.1f s: limit to %d bit/s", time.Since(start).Seconds(), browserCap)
	relay.rate.Store(browserCap)
	time.Sleep(30 * time.Second)
	atEnd := b.layer.Load()
	lifted := time.Now()
	t.Logf("%5.1f s: no limit, relay dropped %d packets", time.Since(start).Seconds(), relay.dropped.Load())
	relay.rate.Store(0)
	recovered := b.waitLayer("f", time.Minute)
	time.Sleep(5 * time.Second)

	samples := b.samples(t)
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

func TestLayerTimes(t *testing.T) {
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	all := []layerSwitch{{at(0), "q"}, {at(5), "h"}, {at(12), "q"}, {at(15), "h"}, {at(25), "f"}}
	times, switches := layerTimes(all, at(10), at(20))
	want := map[string]time.Duration{"q": 3 * time.Second, "h": 7 * time.Second}
	if !maps.Equal(times, want) || switches != 2 {
		t.Errorf("got %v and %d switches, want %v and 2", times, switches, want)
	}
}

// TestBrowserWAN checks in real browsers that a subscriber behind each of wanProfiles gets a layer
// that suits the capacity without freezing. It logs how much of the capacity is used and the share of
// time on each layer.
func TestBrowserWAN(t *testing.T) {
	forEachBrowser(t, func(t *testing.T, open func(*testing.T, string) *browserPage) {
		for _, p := range wanProfiles {
			t.Run(p.name, func(t *testing.T) { testWAN(t, open, p.link) })
		}
	})
}

func testWAN(t *testing.T, open func(*testing.T, string) *browserPage, l link) {
	const settle, measure = 20 * time.Second, 20 * time.Second
	b := startBrowserSession(t, open, l)
	if !b.waitLayer("q", 20*time.Second) {
		t.Fatalf("no video\n%s", b.pageLog(t))
	}
	b.logFeedback(t)
	time.Sleep(settle)
	var before, after map[string]int64
	b.publisher.eval(t, layerBytesJS, &before)
	from, dropped := time.Now(), b.relay.dropped.Load()
	time.Sleep(measure)
	b.publisher.eval(t, layerBytesJS, &after)
	to := time.Now()
	dropped = b.relay.dropped.Load() - dropped

	// A layer that needs at most 70% of the capacity leaves room for audio, overhead and rate changes.
	rids := []string{"q", "h", "f"}
	want := "q"
	for _, rid := range rids {
		rate := float64(after[rid]-before[rid]) * 8 / to.Sub(from).Seconds()
		t.Logf("publisher layer %s: %.0f kbit/s", rid, rate/1000)
		if rate > 0 && rate <= 0.7*float64(l.rate) {
			want = rid
		}
	}
	b.mu.Lock()
	times, switches := layerTimes(b.switches, from, to)
	b.mu.Unlock()
	var suitable time.Duration
	for i, rid := range rids {
		t.Logf("subscriber layer %s: %.0f%% of the time", rid, times[rid].Seconds()/to.Sub(from).Seconds()*100)
		if i >= slices.Index(rids, want) {
			suitable += times[rid]
		}
	}
	share := suitable.Seconds() / to.Sub(from).Seconds()
	t.Logf("subscriber on %s or higher: %.0f%% of the time, %d switches", want, share*100, switches)
	ss := phase(b.samples(t), from, to)
	rate, p50, p95 := b.relay.usage(from, to)
	t.Logf("link: %.0f kbit/s, %.0f%% of the capacity, queueing delay %v median, %v p95, %d packets dropped",
		rate/1000, rate/float64(l.rate)*100, p50.Round(time.Millisecond), p95.Round(time.Millisecond), dropped)
	t.Logf("video: %s", summary(ss))

	if share < minLayerShare {
		t.Errorf("layer %s or higher for %.0f%% of the time, want at least %.0f%%", want, share*100, minLayerShare*100)
	}
	if len(ss) < 2 || ss[0].Frames == ss[len(ss)-1].Frames {
		t.Error("no video")
	} else if g := longestGap(ss); g > time.Second {
		t.Errorf("no frame decoded for %v, want at most 1s", g)
	}
}
