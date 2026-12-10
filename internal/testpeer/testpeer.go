// Package testpeer plays the browser side of a transport in tests: a full,
// controlling ICE agent, the DTLS client and SRTP, built from Pion libraries.
package testpeer

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/webrtc-go/internal/demux"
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
	cands []string
	cert  tls.Certificate
	fp    transport.Fingerprint

	// RTP and RTCP receive the decrypted packets.
	RTP, RTCP chan []byte

	mu     sync.Mutex
	dc     *dtls.Conn
	dm     *demux.Demux
	tx, rx *srtp.Context
}

// New creates a peer with gathered IPv4 loopback host candidates.
func New(t testing.TB) *Peer {
	t.Helper()
	a, err := ice.NewAgent(ice.WithIncludeLoopback(), ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled))
	if err != nil {
		t.Fatal(err)
	}
	p := &Peer{agent: a, RTP: make(chan []byte, 64), RTCP: make(chan []byte, 64)}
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
	dm := demux.NewHandler(conn, p.handle, demux.KindDTLS)
	ep := dm.Endpoint(demux.KindDTLS)
	dc, err := dtls.Client(ep, ep.RemoteAddr(),
		dtls.WithCertificates(p.cert),
		dtls.WithSRTPProtectionProfiles(dtls.SRTP_AEAD_AES_128_GCM, dtls.SRTP_AES128_CM_HMAC_SHA1_80),
		dtls.WithExtendedMasterSecret(dtls.RequireExtendedMasterSecret),
		dtls.WithInsecureSkipVerify(true),
	)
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
	if err := cfg.ExtractSessionKeysFromDTLS(&state, true); err != nil {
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
}

// WriteRTP encrypts and sends one marshaled RTP packet.
func (p *Peer) WriteRTP(pkt []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	enc, err := p.tx.EncryptRTP(nil, pkt, nil)
	if err != nil {
		return err
	}
	_, err = p.dm.Endpoint(demux.KindDTLS).Write(enc)
	return err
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
}
