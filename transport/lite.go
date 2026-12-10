package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/webrtc-go/internal/demux"
	"github.com/mengelbart/webrtc-go/internal/dtls"
	"github.com/mengelbart/webrtc-go/internal/ice"
	"github.com/mengelbart/webrtc-go/internal/pionlog"
	"github.com/mengelbart/webrtc-go/internal/srtp"
)

const (
	// connectTimeout bounds ICE connectivity and the DTLS handshake after Start.
	connectTimeout = 30 * time.Second
	// maxPending is the number of SRTP packets queued while the keys are derived.
	maxPending = 64
	// receiveMTU is the initial size of the receive and send buffers.
	receiveMTU = 1500
)

// Config configures a Transport created by New.
type Config struct {
	// Mux carries the transport's packets. Required.
	Mux *Mux
	// Certificate is the DTLS certificate. Nil generates one.
	Certificate *Certificate
	// PublicAddrs replace the host candidate addresses, e.g. the public
	// addresses of a 1:1 NAT.
	PublicAddrs []netip.Addr
	// IncludeLoopback announces loopback host candidates.
	IncludeLoopback bool
	// Logger receives the transport's log output. Nil uses slog.Default.
	Logger *slog.Logger
}

// New creates an ICE-lite transport on cfg.Mux. It is the DTLS server, so the
// remote side must take the DTLS client role (a=setup:active).
//
// New gathers the host candidates before it returns. LocalParameters carries
// all of them and OnLocalCandidate is never called.
//
// Packet.Received is taken when the mux hands the packet to the transport,
// before decryption. Packet.ECN is ECNNotECT and WriteRTP ignores its ecn
// argument.
func New(cfg Config) (Transport, error) {
	if cfg.Mux == nil {
		return nil, errors.New("transport: config has no mux")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	cert := cfg.Certificate
	if cert == nil {
		var err error
		if cert, err = GenerateCertificate(); err != nil {
			return nil, err
		}
	}
	iceCfg := ice.Config{
		Mux:             cfg.Mux.m,
		IncludeLoopback: cfg.IncludeLoopback,
		LoggerFactory:   pionlog.Factory(log),
	}
	for _, a := range cfg.PublicAddrs {
		iceCfg.NAT1To1IPs = append(iceCfg.NAT1To1IPs, a.String())
	}
	it, err := ice.NewLite(iceCfg)
	if err != nil {
		return nil, err
	}
	creds := it.LocalCredentials()
	ctx, cancel := context.WithCancel(context.Background())
	t := &liteTransport{
		log:  log,
		ice:  it,
		cert: cert,
		local: Parameters{
			ICEUfrag:     creds.Ufrag,
			ICEPassword:  creds.Pwd,
			ICELite:      true,
			Fingerprints: []Fingerprint{cert.Fingerprint()},
			Candidates:   it.LocalCandidates(),
		},
		ctx:    ctx,
		cancel: cancel,
		rxBuf:  make([]byte, receiveMTU),
		txBuf:  make([]byte, receiveMTU),
	}
	it.OnStateChange(t.onICEState)
	return t, nil
}

type pendingPacket struct {
	kind demux.Kind
	data []byte
	at   time.Time
}

type liteTransport struct {
	log    *slog.Logger
	ice    ice.Transport
	cert   *Certificate
	local  Parameters
	ctx    context.Context
	cancel context.CancelFunc
	notify notifier

	mu      sync.Mutex
	state   State
	started bool
	// iceUp is set while ICE is connected.
	iceUp bool
	// tx, conn, dtls and dm are set once the connection is up.
	tx      *srtp.Context
	conn    net.Conn
	dtls    dtls.Session
	dm      *demux.Demux
	onState func(State)
	onRTP   func(Packet)
	onRTCP  func(Packet)

	// rxMu serializes packet delivery.
	rxMu    sync.Mutex
	rx      *srtp.Context
	pending []pendingPacket
	rxBuf   []byte

	txMu  sync.Mutex
	txBuf []byte

	teardownOnce sync.Once
}

func (t *liteTransport) LocalParameters() Parameters {
	p := t.local
	p.Fingerprints = slices.Clone(p.Fingerprints)
	p.Candidates = slices.Clone(p.Candidates)
	return p
}

func (t *liteTransport) Start(remote Parameters) error {
	if remote.ICEUfrag == "" || remote.ICEPassword == "" {
		return errors.New("transport: remote parameters lack ICE credentials")
	}
	if len(remote.Fingerprints) == 0 {
		return errors.New("transport: remote parameters lack a fingerprint")
	}
	t.mu.Lock()
	switch {
	case t.state == StateClosed:
		t.mu.Unlock()
		return ErrClosed
	case t.started:
		t.mu.Unlock()
		return errors.New("transport: already started")
	}
	t.started = true
	t.mu.Unlock()

	if err := t.ice.Start(ice.Credentials{Ufrag: remote.ICEUfrag, Pwd: remote.ICEPassword}); err != nil {
		return err
	}
	t.mu.Lock()
	if t.state == StateNew {
		t.setState(StateConnecting)
	}
	t.mu.Unlock()
	fps := make([]string, len(remote.Fingerprints))
	for i, fp := range remote.Fingerprints {
		fps[i] = fp.String()
	}
	go t.run(fps)
	return nil
}

func (t *liteTransport) AddRemoteCandidate(candidate string) error {
	t.mu.Lock()
	closed := t.state == StateClosed
	t.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return t.ice.AddRemoteCandidate(candidate)
}

func (t *liteTransport) OnLocalCandidate(func(string)) {}

func (t *liteTransport) OnStateChange(h func(State)) {
	t.mu.Lock()
	t.onState = h
	t.mu.Unlock()
}

func (t *liteTransport) OnRTP(h func(Packet)) {
	t.mu.Lock()
	t.onRTP = h
	t.mu.Unlock()
}

func (t *liteTransport) OnRTCP(h func(Packet)) {
	t.mu.Lock()
	t.onRTCP = h
	t.mu.Unlock()
}

func (t *liteTransport) WriteRTP(pkt []byte, _ ECN) (time.Time, error) {
	return t.write(pkt, (*srtp.Context).EncryptRTP)
}

func (t *liteTransport) WriteRTCP(pkt []byte) error {
	_, err := t.write(pkt, (*srtp.Context).EncryptRTCP)
	return err
}

func (t *liteTransport) write(pkt []byte, encrypt func(*srtp.Context, []byte, []byte) ([]byte, error)) (time.Time, error) {
	t.mu.Lock()
	state, tx, conn := t.state, t.tx, t.conn
	t.mu.Unlock()
	if state == StateClosed {
		return time.Time{}, ErrClosed
	}
	if tx == nil || state == StateFailed {
		return time.Time{}, ErrNotConnected
	}
	t.txMu.Lock()
	defer t.txMu.Unlock()
	enc, err := encrypt(tx, t.txBuf[:0], pkt)
	if err != nil {
		return time.Time{}, err
	}
	t.txBuf = enc
	if _, err := conn.Write(enc); err != nil {
		return time.Time{}, err
	}
	return time.Now(), nil
}

func (t *liteTransport) Close() error {
	t.mu.Lock()
	if t.state == StateClosed {
		t.mu.Unlock()
		return nil
	}
	t.setState(StateClosed)
	t.mu.Unlock()
	t.teardown()
	return nil
}

// setState moves to s and queues the state callback. The caller holds mu.
func (t *liteTransport) setState(s State) {
	if t.state == s {
		return
	}
	t.state = s
	t.notify.post(func() {
		t.mu.Lock()
		h := t.onState
		t.mu.Unlock()
		if h != nil {
			h(s)
		}
	})
}

func terminal(s State) bool { return s == StateFailed || s == StateClosed }

// fail moves to StateFailed and releases the connection.
func (t *liteTransport) fail(stage string, err error) {
	t.mu.Lock()
	if terminal(t.state) {
		t.mu.Unlock()
		return
	}
	t.log.Warn("transport failed", "stage", stage, "err", err)
	t.setState(StateFailed)
	t.mu.Unlock()
	// Not inline, fail may run on a Pion callback goroutine that closing the agent waits for.
	go t.teardown()
}

func (t *liteTransport) teardown() {
	t.teardownOnce.Do(func() {
		t.cancel()
		t.mu.Lock()
		d, dm := t.dtls, t.dm
		t.mu.Unlock()
		// DTLS first, so close_notify still goes out over ICE.
		if d != nil {
			_ = d.Close()
		}
		_ = t.ice.Close()
		if dm != nil {
			_ = dm.Close()
		}
	})
}

func (t *liteTransport) onICEState(s ice.State) {
	t.log.Debug("ICE state", "state", s)
	switch s {
	case ice.StateConnected, ice.StateCompleted:
		t.mu.Lock()
		t.iceUp = true
		if t.tx != nil && (t.state == StateConnecting || t.state == StateDisconnected) {
			t.setState(StateConnected)
		}
		t.mu.Unlock()
	case ice.StateDisconnected:
		t.mu.Lock()
		t.iceUp = false
		if t.state == StateConnected {
			t.setState(StateDisconnected)
		}
		t.mu.Unlock()
	case ice.StateFailed:
		t.fail("ICE", errors.New("connectivity checks failed"))
	}
}

// run connects ICE, runs the DTLS handshake, keys SRTP and waits until the
// connection ends.
func (t *liteTransport) run(remoteFingerprints []string) {
	ctx, cancel := context.WithTimeout(t.ctx, connectTimeout)
	defer cancel()
	conn, err := t.ice.Conn(ctx)
	if err != nil {
		t.fail("ICE", err)
		return
	}
	dm := demux.NewHandler(conn, t.handle, demux.KindDTLS)
	t.mu.Lock()
	if terminal(t.state) {
		t.mu.Unlock()
		_ = dm.Close()
		return
	}
	t.dm = dm
	t.mu.Unlock()

	d, err := dtls.Accept(ctx, dm.Endpoint(demux.KindDTLS), dtls.Config{
		Certificate:        t.cert.c,
		RemoteFingerprints: remoteFingerprints,
		LoggerFactory:      pionlog.Factory(t.log),
	})
	if err != nil {
		t.fail("DTLS", err)
		return
	}
	keys, err := srtp.New(d, d.SRTPProtectionProfile(), false)
	if err != nil {
		_ = d.Close()
		t.fail("SRTP", err)
		return
	}
	t.log.Debug("DTLS connected", "srtp_profile", fmt.Sprintf("%#04x", d.SRTPProtectionProfile()))

	t.rxMu.Lock()
	t.rx = keys
	for _, p := range t.pending {
		t.deliver(p.kind, p.data, p.at)
	}
	t.pending = nil
	t.rxMu.Unlock()

	t.mu.Lock()
	if terminal(t.state) {
		t.mu.Unlock()
		_ = d.Close()
		return
	}
	t.tx, t.conn, t.dtls = keys, conn, d
	if t.iceUp {
		t.setState(StateConnected)
	}
	t.mu.Unlock()

	select {
	case <-t.ctx.Done():
		return
	case <-d.Done():
	case <-dm.Done():
	}
	t.mu.Lock()
	if !terminal(t.state) {
		t.log.Debug("connection closed by peer")
		t.setState(StateClosed)
	}
	t.mu.Unlock()
	t.teardown()
}

// handle receives the SRTP and SRTCP packets of the connection.
func (t *liteTransport) handle(kind demux.Kind, b []byte, at time.Time) {
	if kind != demux.KindRTP && kind != demux.KindRTCP {
		return
	}
	t.rxMu.Lock()
	defer t.rxMu.Unlock()
	if t.rx == nil {
		if len(t.pending) < maxPending {
			t.pending = append(t.pending, pendingPacket{kind, bytes.Clone(b), at})
		}
		return
	}
	t.deliver(kind, b, at)
}

// deliver decrypts one packet and passes it to its callback. The caller holds rxMu.
func (t *liteTransport) deliver(kind demux.Kind, b []byte, at time.Time) {
	decrypt := (*srtp.Context).DecryptRTP
	if kind == demux.KindRTCP {
		decrypt = (*srtp.Context).DecryptRTCP
	}
	out, err := decrypt(t.rx, t.rxBuf[:0], b)
	if err != nil {
		t.log.Debug("drop packet", "kind", kind, "err", err)
		return
	}
	t.rxBuf = out
	t.mu.Lock()
	h := t.onRTP
	if kind == demux.KindRTCP {
		h = t.onRTCP
	}
	t.mu.Unlock()
	if h != nil {
		h(Packet{Data: out, Received: at, ECN: ECNNotECT})
	}
}
