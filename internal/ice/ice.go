// Package ice wraps pion/ice as an ICE-lite server transport on a shared UDP mux.
package ice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/mengelbart/webrtc-go/internal/pionlog"
	"github.com/pion/ice/v5"
)

// State is the ICE connection state.
type State string

// ICE connection states.
const (
	StateNew          State = "new"
	StateChecking     State = "checking"
	StateConnected    State = "connected"
	StateCompleted    State = "completed"
	StateDisconnected State = "disconnected"
	StateFailed       State = "failed"
	StateClosed       State = "closed"
)

// Credentials are ICE username fragment and password.
type Credentials struct {
	Ufrag string
	Pwd   string
}

// Transport is the server side of one ICE session.
type Transport interface {
	// LocalCredentials returns the local ufrag and pwd.
	LocalCredentials() Credentials
	// LocalCandidates returns the local candidates as SDP attribute values without the "candidate:" prefix.
	LocalCandidates() []string
	// OnStateChange registers a callback for connection state changes. Call it before Start.
	OnStateChange(func(State))
	// Start begins answering connectivity checks from the remote peer.
	Start(remote Credentials) error
	// AddRemoteCandidate adds a trickled remote candidate. Empty and mDNS candidates are ignored.
	AddRemoteCandidate(candidate string) error
	// Conn blocks until a candidate pair is selected and returns the connection over it.
	Conn(ctx context.Context) (net.Conn, error)
	Close() error
}

// UDPMux multiplexes all ICE sessions over one net.PacketConn.
type UDPMux struct {
	mux *ice.UDPMuxDefault
}

// NewUDPMux creates a mux on conn. Closing the mux closes conn.
// A nil log uses slog.Default.
func NewUDPMux(conn net.PacketConn, log *slog.Logger) (*UDPMux, error) {
	mux, err := ice.NewUDPMuxDefault(ice.UDPMuxParams{
		Logger:  pionlog.Factory(log).NewLogger("ice-mux"),
		UDPConn: conn,
	})
	if err != nil {
		return nil, err
	}
	return &UDPMux{mux: mux}, nil
}

// ListenUDPMux opens a UDP socket on addr and creates a mux on it.
func ListenUDPMux(addr string, log *slog.Logger) (*UDPMux, error) {
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	m, err := NewUDPMux(conn, log)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return m, nil
}

// LocalAddr returns the address of the underlying socket.
func (m *UDPMux) LocalAddr() net.Addr { return m.mux.LocalAddr() }

// Close closes the mux and its socket.
func (m *UDPMux) Close() error { return m.mux.Close() }

// Config configures lite transports.
type Config struct {
	Mux *UDPMux
	// NAT1To1IPs replace the host candidate addresses, e.g. the public IP of a 1:1 NAT.
	NAT1To1IPs []string
	// IncludeLoopback advertises loopback host candidates.
	IncludeLoopback bool
	// Logger receives Pion log output. A nil Logger uses slog.Default.
	Logger *slog.Logger
}

// gatherTimeout bounds host candidate gathering on the mux.
const gatherTimeout = 5 * time.Second

type lite struct {
	agent      *ice.Agent
	local      Credentials
	candidates []string

	mu   sync.Mutex
	conn *ice.Conn
}

// NewLite creates an ICE-lite transport in the controlled role and gathers its host candidates.
func NewLite(cfg Config) (Transport, error) {
	if cfg.Mux == nil {
		return nil, errors.New("ice: config has no mux")
	}
	opts := []ice.AgentOption{
		ice.WithICELite(true),
		ice.WithUDPMux(cfg.Mux.mux),
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
	}
	if len(cfg.NAT1To1IPs) > 0 {
		opts = append(opts, ice.WithAddressRewriteRules(ice.AddressRewriteRule{
			External:        cfg.NAT1To1IPs,
			AsCandidateType: ice.CandidateTypeHost,
			Mode:            ice.AddressRewriteReplace,
		}))
	}
	if cfg.IncludeLoopback {
		opts = append(opts, ice.WithIncludeLoopback())
	}
	opts = append(opts, ice.WithLoggerFactory(pionlog.Factory(cfg.Logger)))
	agent, err := ice.NewAgent(opts...)
	if err != nil {
		return nil, err
	}
	t := &lite{agent: agent}
	if err := t.gather(); err != nil {
		_ = agent.Close()
		return nil, err
	}
	return t, nil
}

func (t *lite) gather() error {
	var mu sync.Mutex
	done := make(chan struct{})
	if err := t.agent.OnCandidate(func(c ice.Candidate) {
		mu.Lock()
		defer mu.Unlock()
		if c == nil {
			close(done)
			return
		}
		t.candidates = append(t.candidates, c.Marshal())
	}); err != nil {
		return err
	}
	if err := t.agent.Gather(
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost}),
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6}),
	); err != nil {
		return err
	}
	select {
	case <-done:
	case <-time.After(gatherTimeout):
		return errors.New("ice: gathering timed out")
	}
	ufrag, pwd, err := t.agent.GetLocalUserCredentials()
	if err != nil {
		return err
	}
	t.local = Credentials{Ufrag: ufrag, Pwd: pwd}
	mu.Lock()
	defer mu.Unlock()
	if len(t.candidates) == 0 {
		return errors.New("ice: no host candidates")
	}
	return nil
}

func (t *lite) LocalCredentials() Credentials { return t.local }

func (t *lite) LocalCandidates() []string { return t.candidates }

func (t *lite) OnStateChange(f func(State)) {
	_ = t.agent.OnConnectionStateChange(func(s ice.ConnectionState) { f(State(strings.ToLower(s.String()))) })
}

func (t *lite) Start(remote Credentials) error {
	conn, err := t.agent.StartAccept(remote.Ufrag, remote.Pwd)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.conn = conn
	t.mu.Unlock()
	return nil
}

func (t *lite) AddRemoteCandidate(candidate string) error {
	candidate = strings.TrimSpace(strings.TrimPrefix(candidate, "a="))
	if candidate == "" {
		return nil
	}
	c, err := ice.UnmarshalCandidate(candidate)
	if err != nil {
		return err
	}
	if strings.HasSuffix(c.Address(), ".local") {
		return nil
	}
	return t.agent.AddRemoteCandidate(c)
}

func (t *lite) Conn(ctx context.Context) (net.Conn, error) {
	t.mu.Lock()
	conn := t.conn
	t.mu.Unlock()
	if conn == nil {
		return nil, errors.New("ice: transport not started")
	}
	if err := t.agent.AwaitConnect(ctx); err != nil {
		return nil, fmt.Errorf("ice: %w", err)
	}
	return conn, nil
}

func (t *lite) Close() error { return t.agent.Close() }
