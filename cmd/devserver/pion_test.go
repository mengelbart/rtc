package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mengelbart/rtc/cmd/devserver/internal/pionclient"
	"github.com/mengelbart/rtc/jsep"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"golang.org/x/net/websocket"
)

// pionServer is an in-process devserver.
type pionServer struct {
	url, origin string
	sfu         *sfu
	// pubRTP counts the packets the server decrypted from all publishers.
	pubRTP atomic.Int64
	ssrcs  sync.Map
}

func newPionServer(t *testing.T) *pionServer {
	t.Helper()
	h, _ := newTestSFU(t)
	s := &pionServer{sfu: h}
	h.onRTP = func(hdr *rtp.Header, _ int) {
		s.pubRTP.Add(1)
		s.ssrcs.Store(hdr.SSRC, true)
	}
	srv := httptest.NewServer(newMux(http.Dir(t.TempDir()), h, slog.New(slog.DiscardHandler)))
	t.Cleanup(srv.Close)
	s.url, s.origin = "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", srv.URL
	return s
}

// pionRig is a pion/webrtc client signaling with a devserver over its WebSocket endpoint.
type pionRig struct {
	t      *testing.T
	server *pionServer
	client *pionclient.Client
	ws     *websocket.Conn
	msgs   chan Message
	wsMu   sync.Mutex

	candMu sync.Mutex
	cands  []string

	pubOffer, pubAnswer, subOffer, subAnswer string
}

func newPionRig(t *testing.T, server *pionServer, cfg pionclient.Config) *pionRig {
	t.Helper()
	r := &pionRig{t: t, server: server, msgs: make(chan Message, 16)}
	var err error
	r.ws, err = websocket.Dial(server.url, "", server.origin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.ws.Close() })
	go func() {
		for {
			var m Message
			if err := websocket.JSON.Receive(r.ws, &m); err != nil {
				return
			}
			r.msgs <- m
		}
	}()
	if r.client, err = pionclient.New(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.client.Close() })
	return r
}

// newPionPair returns two clients of one server, each subscribed to the other.
func newPionPair(t *testing.T, a, b pionclient.Config) (*pionRig, *pionRig) {
	t.Helper()
	s := newPionServer(t)
	return newPionRig(t, s, a), newPionRig(t, s, b)
}

func (r *pionRig) send(m Message) {
	r.t.Helper()
	r.wsMu.Lock()
	defer r.wsMu.Unlock()
	if err := websocket.JSON.Send(r.ws, m); err != nil {
		r.t.Error(err)
	}
}

// trickle forwards the candidates gathered by one connection to the server.
func (r *pionRig) trickle(target string, ch <-chan webrtc.ICECandidateInit) {
	go func() {
		for c := range ch {
			r.candMu.Lock()
			r.cands = append(r.cands, c.Candidate)
			r.candMu.Unlock()
			r.send(Message{Type: TypeCandidate, Target: target, Candidate: &ICECandidate{Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex}})
		}
	}()
}

// publish sends the publisher offer and applies the server's answer.
func (r *pionRig) publish() {
	t := r.t
	t.Helper()
	var err error
	if r.pubOffer, err = r.client.Offer(); err != nil {
		t.Fatal(err)
	}
	r.send(Message{Type: TypePublishOffer, SDP: r.pubOffer})
	r.trickle(TargetPublish, r.client.PubCandidates)
	r.pubAnswer = r.receive(TypePublishAnswer)
	if err := r.client.SetPublishAnswer(r.pubAnswer); err != nil {
		t.Fatal(err)
	}
}

// subscribe answers the next subscribe offer.
func (r *pionRig) subscribe() {
	t := r.t
	t.Helper()
	r.subOffer = r.receive(TypeSubscribeOffer)
	var err error
	if r.subAnswer, err = r.client.Answer(r.subOffer); err != nil {
		t.Fatal(err)
	}
	r.send(Message{Type: TypeSubscribeAnswer, SDP: r.subAnswer})
	r.trickle(TargetSubscribe, r.client.SubCandidates)
}

func (r *pionRig) receive(typ string) string {
	r.t.Helper()
	select {
	case m := <-r.msgs:
		if m.Type != typ {
			r.t.Fatalf("server message %+v, want %s", m, typ)
		}
		return m.SDP
	case <-time.After(10 * time.Second):
		r.t.Fatalf("no %s", typ)
	}
	return ""
}

// negotiate joins both clients and runs their offer/answer exchanges.
func negotiate(a, b *pionRig) {
	a.t.Helper()
	a.publish()
	b.publish()
	b.subscribe()
	a.subscribe()
}

// requireCandidate fails unless the client trickled a candidate containing substr.
func (r *pionRig) requireCandidate(substr string) {
	r.t.Helper()
	r.candMu.Lock()
	defer r.candMu.Unlock()
	for _, c := range r.cands {
		if strings.Contains(c, substr) {
			return
		}
	}
	r.t.Fatalf("no %q candidate in %q", substr, r.cands)
}

// expectNoError fails the test if the server reports an error within d.
func (r *pionRig) expectNoError(d time.Duration) {
	r.t.Helper()
	select {
	case m := <-r.msgs:
		r.t.Fatalf("server message %+v", m)
	case <-time.After(d):
	}
}

// requireFlow fails unless n more packets are counted within the timeout.
func requireFlow(t *testing.T, name string, counter func() int64, n int64, timeout time.Duration) {
	t.Helper()
	start := counter()
	deadline := time.Now().Add(timeout)
	for counter()-start < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s stopped flowing: %d of %d packets in %v", name, counter()-start, n, timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// connect negotiates, connects and checks that media flows between the clients twice.
func connect(a, b *pionRig) {
	t := a.t
	t.Helper()
	negotiate(a, b)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, r := range []*pionRig{a, b} {
		if err := r.client.Connected(ctx); err != nil {
			t.Fatal(err)
		}
		r.client.StartMedia()
	}
	for round := 0; round < 2; round++ {
		requireFlow(t, "publisher to server", a.server.pubRTP.Load, 20, 10*time.Second)
		for _, r := range []*pionRig{a, b} {
			requireFlow(t, "video", func() int64 { return r.client.Received(pionclient.Video) }, 20, 10*time.Second)
		}
		if a.client.Sent(pionclient.Audio) > 0 {
			requireFlow(t, "audio", func() int64 { return b.client.Received(pionclient.Audio) }, 20, 10*time.Second)
		}
	}
}

func TestPionForward(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  pionclient.Config
	}{
		{"passive", pionclient.Config{}},
		{"active", pionclient.Config{AnswerActive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := newPionPair(t, tc.cfg, tc.cfg)
			connect(a, b)
			if !strings.Contains(a.subAnswer, "a=setup:"+tc.name) {
				t.Fatalf("subscribe answer without a=setup:%s", tc.name)
			}
			a.expectNoError(100 * time.Millisecond)
		})
	}
}

func TestPionSimulcast(t *testing.T) {
	a, b := newPionPair(t, pionclient.Config{Simulcast: []string{"q", "h", "f"}}, pionclient.Config{NoAudio: true})
	connect(a, b)
	// a's audio and three video layers and b's video reach the server.
	a.requireSSRCs(5, 5*time.Second)
}

// TestPionGCCRampUp checks that the server's feedback raises the estimate of a publisher running
// GCC until it sends all three layers, and that the paced subscriber is switched from the lowest
// to the highest one.
func TestPionGCCRampUp(t *testing.T) {
	t.Run("transport-cc", func(t *testing.T) { testPionGCCRampUp(t, false) })
	t.Run("ccfb", func(t *testing.T) { testPionGCCRampUp(t, true) })
}

func testPionGCCRampUp(t *testing.T, ccfb bool) {
	s := newPionServer(t)
	r := newPionRig(t, s, pionclient.Config{Simulcast: []string{"q", "h", "f"}, GCC: true, CCFB: ccfb})
	other := newPionRig(t, s, pionclient.Config{NoAudio: true, CCFB: ccfb})
	connect(r, other)
	if got := strings.Contains(r.pubAnswer, "a=rtcp-fb:* ack ccfb\r\n"); got != ccfb {
		t.Errorf("publish answer accepts CCFB: %v, want %v", got, ccfb)
	}
	if got := strings.Contains(r.pubAnswer, "transport-"); got == ccfb {
		t.Errorf("publish answer accepts transport-cc: %v, want %v", got, !ccfb)
	}
	if got := strings.Contains(other.subAnswer, "ack ccfb"); got != ccfb {
		t.Errorf("subscribe answer accepts CCFB: %v, want %v", got, ccfb)
	}
	if other.client.ReceivedLayer(0) == 0 || other.client.ReceivedLayer(2) != 0 {
		t.Fatal("subscriber received layer f before the ramp-up")
	}
	r.requireSSRCs(5, 30*time.Second)
	if got, want := r.client.TargetBitrate(), pionclient.LayerThresholds[2]; got < want {
		t.Fatalf("estimate %d bit/s, want at least %d", got, want)
	}
	requireFlow(t, "highest layer", func() int64 { return other.client.ReceivedLayer(2) }, 20, 30*time.Second)
}

// requireSSRCs fails unless the server sees n publisher SSRCs within the timeout.
func (r *pionRig) requireSSRCs(n int, timeout time.Duration) {
	r.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		seen := 0
		r.server.ssrcs.Range(func(_, _ any) bool { seen++; return true })
		if seen >= n {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("server saw %d publisher SSRCs, want %d, estimate %d bit/s", seen, n, r.client.TargetBitrate())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPionCandidateTypes trickles every candidate type the pion client can emit and the other types ICE defines.
func TestPionCandidateTypes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    pionclient.Config
		expect string
	}{
		{"mdns", pionclient.Config{MDNS: true}, ".local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, other := newPionPair(t, tc.cfg, pionclient.Config{})
			connect(r, other)
			r.requireCandidate(tc.expect)
			r.expectNoError(300 * time.Millisecond)
		})
	}
	t.Run("synthetic", func(t *testing.T) {
		r, other := newPionPair(t, pionclient.Config{}, pionclient.Config{})
		connect(r, other)
		for _, c := range []string{
			"candidate:1 1 udp 1686052607 203.0.113.7 40000 typ srflx raddr 10.0.0.2 rport 40000",
			"candidate:2 1 udp 41885439 203.0.113.8 40001 typ relay raddr 203.0.113.7 rport 40000",
			"candidate:3 1 udp 1845501695 203.0.113.9 40002 typ prflx raddr 10.0.0.2 rport 40002",
			"candidate:4 1 tcp 1518280447 10.0.0.2 9 typ host tcptype active",
			"candidate:5 1 udp 2113937151 0b1c2d3e-4f50-4162-8374-95a6b7c8d9e0.local 40003 typ host",
			"candidate:6 1 udp 2113937151 fe80::1 40004 typ host",
			"",
		} {
			for _, target := range []string{TargetPublish, TargetSubscribe} {
				r.send(Message{Type: TypeCandidate, Target: target, Candidate: &ICECandidate{Candidate: c}})
			}
		}
		r.expectNoError(300 * time.Millisecond)
		requireFlow(t, "video", func() int64 { return r.client.Received(pionclient.Video) }, 20, 10*time.Second)
	})
}

// TestPionFixtures records the pion offers and answers under testdata/sdp when UPDATE_FIXTURES is set
// and otherwise checks that the recorded files are still accepted.
func TestPionFixtures(t *testing.T) {
	dir := filepath.Join("..", "..", "testdata", "sdp")
	update := os.Getenv("UPDATE_FIXTURES") != ""
	record := func(name, sdp string) {
		path := filepath.Join(dir, name)
		if update {
			sdp = strings.ReplaceAll(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n", "\r\n")
			if err := os.WriteFile(path, []byte(sdp), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v, run with UPDATE_FIXTURES=1", err)
		}
		d, err := jsep.Parse(string(raw))
		if err != nil {
			t.Fatal(err)
		}
		if err := jsep.DefaultRules.Check(d); err != nil {
			t.Fatalf("%s: Check = %v", name, err)
		}
	}
	if !update {
		record("pion-4-audio-video.sdp", "")
		record("pion-4-simulcast.sdp", "")
		record("answers/pion-4-subscribe.sdp", "")
		record("answers/pion-4-lite-passive-answer.sdp", "")
		return
	}
	for _, tc := range []struct {
		name string
		cfg  pionclient.Config
	}{
		{"pion-4-audio-video.sdp", pionclient.Config{}},
		{"pion-4-simulcast.sdp", pionclient.Config{Simulcast: []string{"q", "h", "f"}}},
	} {
		r, other := newPionPair(t, tc.cfg, pionclient.Config{})
		negotiate(r, other)
		record(tc.name, r.pubOffer)
		if tc.name == "pion-4-audio-video.sdp" {
			record("answers/pion-4-lite-passive-answer.sdp", r.subAnswer)
			c, err := pionclient.New(pionclient.Config{AnswerActive: true})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			answer, err := c.Answer(r.subOffer)
			if err != nil {
				t.Fatal(err)
			}
			record("answers/pion-4-subscribe.sdp", answer)
		}
	}
}
