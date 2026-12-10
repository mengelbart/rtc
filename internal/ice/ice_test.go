package ice

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/ice/v5"
)

// newFullAgent returns a controlling full ICE agent with gathered loopback host candidates.
func newFullAgent(t *testing.T) (*ice.Agent, []ice.Candidate) {
	t.Helper()
	a, err := ice.NewAgent(ice.WithIncludeLoopback(), ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	var cands []ice.Candidate
	done := make(chan struct{})
	if err := a.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			close(done)
			return
		}
		cands = append(cands, c)
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Gather(
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost}),
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}),
	); err != nil {
		t.Fatal(err)
	}
	<-done
	return a, cands
}

// connectPair connects a full agent to a new lite transport.
func connectPair(t *testing.T, cfg Config, onState func(State)) (server, client net.Conn) {
	t.Helper()
	lite, err := NewLite(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lite.Close() })
	if onState != nil {
		lite.OnStateChange(onState)
	}

	full, fullCands := newFullAgent(t)
	ufrag, pwd, err := full.GetLocalUserCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if err := lite.Start(Credentials{Ufrag: ufrag, Pwd: pwd}); err != nil {
		t.Fatal(err)
	}
	for _, c := range fullCands {
		if err := lite.AddRemoteCandidate("candidate:" + c.Marshal()); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range lite.LocalCandidates() {
		c, err := ice.UnmarshalCandidate(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := full.AddRemoteCandidate(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := full.SetRemoteICELite(true); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cred := lite.LocalCredentials()
	clientConn, err := full.Dial(ctx, cred.Ufrag, cred.Pwd)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, err := lite.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return serverConn, clientConn
}

func newLoopbackMux(t *testing.T) *UDPMux {
	t.Helper()
	m, err := ListenUDPMux("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func TestLiteConnects(t *testing.T) {
	states := make(chan State, 8)
	server, client := connectPair(t, Config{Mux: newLoopbackMux(t), IncludeLoopback: true}, func(s State) { states <- s })
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := server.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf[:n], []byte("ping")) {
		t.Fatalf("got %q", buf[:n])
	}
	if _, err := server.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err = client.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf[:n], []byte("pong")) {
		t.Fatalf("got %q", buf[:n])
	}
	timeout := time.After(5 * time.Second)
	for s := StateNew; s != StateConnected; {
		select {
		case s = <-states:
		case <-timeout:
			t.Fatal("no connected state")
		}
	}
}

func TestNAT1To1(t *testing.T) {
	lite, err := NewLite(Config{Mux: newLoopbackMux(t), IncludeLoopback: true, NAT1To1IPs: []string{"203.0.113.7"}})
	if err != nil {
		t.Fatal(err)
	}
	defer lite.Close()
	for _, c := range lite.LocalCandidates() {
		if !strings.Contains(c, " 203.0.113.7 ") {
			t.Fatalf("candidate not rewritten: %s", c)
		}
	}
}

func TestAddRemoteCandidateIgnored(t *testing.T) {
	lite, err := NewLite(Config{Mux: newLoopbackMux(t), IncludeLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	defer lite.Close()
	for _, c := range []string{"", "candidate:1 1 udp 2122260223 4f1c2b6e-7d3a-4b52-9a0e-8b5f7c1d2e3f.local 54321 typ host"} {
		if err := lite.AddRemoteCandidate(c); err != nil {
			t.Fatalf("%q: %v", c, err)
		}
	}
}
