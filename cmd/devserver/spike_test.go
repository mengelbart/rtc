package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mengelbart/webrtc-go/internal/ice"
	pice "github.com/pion/ice/v5"
	"github.com/pion/sdp/v3"
)

type fakePeer struct {
	msgs chan Message
}

func (p *fakePeer) ID() string { return "test" }

func (p *fakePeer) Send(m Message) error {
	p.msgs <- m
	return nil
}

// testClient plays the browser side of a publish connection with a full ICE agent.
type testClient struct {
	agent *pice.Agent
	cands []pice.Candidate
}

func newTestClient(t *testing.T) *testClient {
	t.Helper()
	a, err := pice.NewAgent(pice.WithIncludeLoopback(), pice.WithMulticastDNSMode(pice.MulticastDNSModeDisabled))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	c := &testClient{agent: a}
	done := make(chan struct{})
	if err := a.OnCandidate(func(cand pice.Candidate) {
		if cand == nil {
			close(done)
			return
		}
		c.cands = append(c.cands, cand)
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Gather(
		pice.WithCandidateTypes([]pice.CandidateType{pice.CandidateTypeHost}),
		pice.WithNetworkTypes([]pice.NetworkType{pice.NetworkTypeUDP4}),
	); err != nil {
		t.Fatal(err)
	}
	<-done
	return c
}

// offer returns chromeLikeOffer with the client's ICE credentials and fingerprint.
func (c *testClient) offer(t *testing.T, fingerprint string) string {
	t.Helper()
	ufrag, pwd, err := c.agent.GetLocalUserCredentials()
	if err != nil {
		t.Fatal(err)
	}
	o := strings.ReplaceAll(chromeLikeOffer, "a=ice-ufrag:remU", "a=ice-ufrag:"+ufrag)
	o = strings.ReplaceAll(o, "a=ice-pwd:remotepasswordremotepassword", "a=ice-pwd:"+pwd)
	if fingerprint != "" {
		o = strings.ReplaceAll(o, "a=fingerprint:sha-256 11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00", "a=fingerprint:"+fingerprint)
	}
	return o
}

// dial connects to the ICE-lite server described by answer.
func (c *testClient) dial(t *testing.T, answer string) net.Conn {
	t.Helper()
	var s sdp.SessionDescription
	if err := s.UnmarshalString(answer); err != nil {
		t.Fatal(err)
	}
	md := s.MediaDescriptions[0]
	ufrag, _ := md.Attribute("ice-ufrag")
	pwd, _ := md.Attribute("ice-pwd")
	for _, a := range md.Attributes {
		if a.Key != "candidate" {
			continue
		}
		cand, err := pice.UnmarshalCandidate(a.Value)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.agent.AddRemoteCandidate(cand); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.agent.SetRemoteICELite(true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := c.agent.Dial(ctx, ufrag, pwd)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func newTestSpikeHandler(t *testing.T) *spikeHandler {
	t.Helper()
	mux, err := ice.ListenUDPMux("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	return newSpikeHandler(slog.New(slog.NewTextHandler(io.Discard, nil)), ice.Config{Mux: mux, IncludeLoopback: true})
}

// publish sends the client's offer to h and returns the answer.
func publish(t *testing.T, h *spikeHandler, p *fakePeer, offer string, client *testClient) string {
	t.Helper()
	if err := h.Handle(p, Message{Type: TypePublishOffer, SDP: offer}); err != nil {
		t.Fatal(err)
	}
	for _, c := range client.cands {
		if err := h.Handle(p, Message{Type: TypeCandidate, Target: TargetPublish, Candidate: &ICECandidate{Candidate: "candidate:" + c.Marshal()}}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case m := <-p.msgs:
		if m.Type != TypePublishAnswer {
			t.Fatalf("got %+v", m)
		}
		return m.SDP
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	return ""
}

func TestSpikeICE(t *testing.T) {
	h := newTestSpikeHandler(t)
	p := &fakePeer{msgs: make(chan Message, 4)}
	defer h.Disconnect(p)
	client := newTestClient(t)

	answer := publish(t, h, p, client.offer(t, ""), client)
	if !strings.Contains(answer, "a=ice-lite") {
		t.Fatalf("answer is not ice-lite:\n%s", answer)
	}
	client.dial(t, answer)
}
