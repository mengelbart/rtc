// Package testpeer plays the browser side of a transport in tests: a full,
// controlling ICE agent, DTLS in either role and SRTP, built from Pion libraries.
package testpeer

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/webrtc-go/internal/demux"
	"github.com/mengelbart/webrtc-go/internal/sock"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/fingerprint"
	"github.com/pion/dtls/v4/pkg/crypto/selfsign"
	"github.com/pion/ice/v5"
	"github.com/pion/srtp/v3"
)

// Peer is one browser-like endpoint.
type Peer struct {
	agent *ice.Agent
	sock  *sock.Conn
	mux   *ice.UDPMuxDefault
	strip *sock.StripConn
	cands []string
	cert  tls.Certificate
	fp    transport.Fingerprint

	// RTP and RTCP receive the decrypted packets.
	RTP, RTCP chan []byte
	// RTPECN receives the ECN codepoint of each packet sent to RTP, if the
	// peer runs on a conn with ECN.
	RTPECN chan transport.ECN

	mu     sync.Mutex
	dc     *dtls.Conn
	dm     *demux.Demux
	tx, rx *srtp.Context
}

// New creates a peer with gathered IPv4 loopback host candidates.
func New(t testing.TB) *Peer {
	t.Helper()
	return newPeer(t, nil, ice.WithIncludeLoopback())
}

// NewOnConn creates a peer whose only host candidate is the address of conn,
// for example a netsim PacketConn. The peer reads and writes ECN on conn if it
// supports it and does not close conn.
func NewOnConn(t testing.TB, conn net.PacketConn) *Peer {
	t.Helper()
	sc := sock.Wrap(conn, false)
	mux, err := ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: sc})
	if err != nil {
		t.Fatal(err)
	}
	p := newPeer(t, sc, ice.WithUDPMux(mux), ice.WithIncludeLoopback())
	p.mux = mux
	return p
}

func newPeer(t testing.TB, sc *sock.Conn, opts ...ice.AgentOption) *Peer {
	t.Helper()
	a, err := ice.NewAgent(append(opts, ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled))...)
	if err != nil {
		t.Fatal(err)
	}
	p := &Peer{
		agent:  a,
		sock:   sc,
		RTP:    make(chan []byte, 64),
		RTCP:   make(chan []byte, 64),
		RTPECN: make(chan transport.ECN, 64),
	}
	t.Cleanup(p.Close)
	done := make(chan struct{})
	if err := a.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			close(done)
			return
		}
		p.cands = append(p.cands, "candidate:"+c.Marshal())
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
	if p.cert, err = selfsign.GenerateSelfSigned(); err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(p.cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	v, err := fingerprint.Fingerprint(leaf, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	p.fp = transport.Fingerprint{Algorithm: "sha-256", Value: strings.ToUpper(v)}
	return p
}

// Parameters returns the peer's ICE credentials, fingerprint and candidates.
func (p *Peer) Parameters() transport.Parameters {
	ufrag, pwd, _ := p.agent.GetLocalUserCredentials()
	return transport.Parameters{
		ICEUfrag:     ufrag,
		ICEPassword:  pwd,
		Fingerprints: []transport.Fingerprint{p.fp},
		Candidates:   p.cands,
	}
}

// Connect dials the ICE-lite side described by remote, runs the DTLS client
// handshake and keys SRTP.
func (p *Peer) Connect(ctx context.Context, remote transport.Parameters) error {
	return p.connect(ctx, remote, transport.DTLSClient)
}

// ConnectServer is Connect with the peer as DTLS server.
func (p *Peer) ConnectServer(ctx context.Context, remote transport.Parameters) error {
	return p.connect(ctx, remote, transport.DTLSServer)
}

func (p *Peer) connect(ctx context.Context, remote transport.Parameters, role transport.DTLSRole) error {
	for _, s := range remote.Candidates {
		c, err := ice.UnmarshalCandidate(s)
		if err != nil {
			return err
		}
		if err := p.agent.AddRemoteCandidate(c); err != nil {
			return err
		}
	}
	if err := p.agent.SetRemoteICELite(remote.ICELite); err != nil {
		return err
	}
	conn, err := p.agent.Dial(ctx, remote.ICEUfrag, remote.ICEPassword)
	if err != nil {
		return fmt.Errorf("ICE: %w", err)
	}
	var dconn net.Conn = conn
	if p.sock != nil {
		p.strip = sock.NewStripConn(conn)
		dconn = p.strip
	}
	dm := demux.NewHandler(dconn, p.handle, demux.KindDTLS)
	ep := dm.Endpoint(demux.KindDTLS)
	certs := dtls.WithCertificates(p.cert)
	profiles := dtls.WithSRTPProtectionProfiles(dtls.SRTP_AEAD_AES_128_GCM, dtls.SRTP_AES128_CM_HMAC_SHA1_80)
	ems := dtls.WithExtendedMasterSecret(dtls.RequireExtendedMasterSecret)
	var dc *dtls.Conn
	if role == transport.DTLSClient {
		dc, err = dtls.Client(ep, ep.RemoteAddr(), certs, profiles, ems, dtls.WithInsecureSkipVerify(true))
	} else {
		dc, err = dtls.Server(ep, ep.RemoteAddr(), certs, profiles, ems, dtls.WithClientAuth(dtls.RequireAnyClientCert))
	}
	if err != nil {
		_ = dm.Close()
		return err
	}
	if err := dc.HandshakeContext(ctx); err != nil {
		_ = dm.Close()
		return fmt.Errorf("DTLS: %w", err)
	}
	profile, _ := dc.SelectedSRTPProtectionProfile()
	state, _ := dc.ConnectionState()
	cfg := srtp.Config{Profile: srtp.ProtectionProfile(profile)}
	if err := cfg.ExtractSessionKeysFromDTLS(&state, role == transport.DTLSClient); err != nil {
		return err
	}
	tx, err := srtp.CreateContext(cfg.Keys.LocalMasterKey, cfg.Keys.LocalMasterSalt, cfg.Profile)
	if err != nil {
		return err
	}
	rx, err := srtp.CreateContext(cfg.Keys.RemoteMasterKey, cfg.Keys.RemoteMasterSalt, cfg.Profile)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.dc, p.dm, p.tx, p.rx = dc, dm, tx, rx
	p.mu.Unlock()
	return nil
}

func (p *Peer) handle(kind demux.Kind, b []byte, _ time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rx == nil {
		return
	}
	var out []byte
	var err error
	var meta sock.Meta
	if p.strip != nil {
		meta = p.strip.Meta()
	}
	ch := p.RTP
	switch kind {
	case demux.KindRTP:
		out, err = p.rx.DecryptRTP(nil, b, nil)
	case demux.KindRTCP:
		out, err = p.rx.DecryptRTCP(nil, b, nil)
		ch = p.RTCP
	default:
		return
	}
	if err != nil {
		return
	}
	select {
	case ch <- out:
	default:
	}
	if kind == demux.KindRTP {
		select {
		case p.RTPECN <- transport.ECN(meta.ECN):
		default:
		}
	}
}

// WriteRTP encrypts and sends one marshaled RTP packet.
func (p *Peer) WriteRTP(pkt []byte) error {
	return p.WriteRTPECN(pkt, transport.ECNNotECT)
}

// WriteRTPECN is like WriteRTP and marks the packet with ecn if the peer runs
// on a conn with ECN.
func (p *Peer) WriteRTPECN(pkt []byte, ecn transport.ECN) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	enc, err := p.tx.EncryptRTP(nil, pkt, nil)
	if err != nil {
		return err
	}
	ep := p.dm.Endpoint(demux.KindDTLS)
	write := func() error {
		_, err := ep.Write(enc)
		return err
	}
	if p.sock == nil {
		return write()
	}
	return p.sock.WithECN(ep.RemoteAddr(), uint8(ecn), write)
}

// WriteRTCP encrypts and sends one marshaled compound RTCP packet.
func (p *Peer) WriteRTCP(pkt []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	enc, err := p.tx.EncryptRTCP(nil, pkt, nil)
	if err != nil {
		return err
	}
	_, err = p.dm.Endpoint(demux.KindDTLS).Write(enc)
	return err
}

// CloseDTLS sends close_notify and keeps ICE running.
func (p *Peer) CloseDTLS() error {
	p.mu.Lock()
	dc := p.dc
	p.mu.Unlock()
	if dc == nil {
		return nil
	}
	return dc.Close()
}

// Close closes DTLS and the ICE agent.
func (p *Peer) Close() {
	_ = p.CloseDTLS()
	p.mu.Lock()
	dm := p.dm
	p.mu.Unlock()
	if dm != nil {
		_ = dm.Close()
	}
	_ = p.agent.Close()
	if p.mux != nil {
		_ = p.mux.Close()
	}
}
