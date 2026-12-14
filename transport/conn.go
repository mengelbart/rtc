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

	"github.com/mengelbart/rtc/internal/demux"
	"github.com/mengelbart/rtc/internal/dtls"
	"github.com/mengelbart/rtc/internal/ice"
	"github.com/mengelbart/rtc/internal/sock"
	"github.com/mengelbart/rtc/internal/srtp"
)

const (
	// connectTimeout bounds ICE connectivity and the DTLS handshake after Start.
	connectTimeout = 30 * time.Second
	// maxPending is the number of SRTP packets queued while the keys are derived.
	maxPending = 64
	// receiveMTU is the initial size of the receive and send buffers.
	receiveMTU = 1500
)

// Config configures a Conn created by New.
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

// New creates an ICE-lite Conn on cfg.Mux. Start sets its DTLS role. As
// DTLS client it sends the ClientHello once the controlling peer nominates a
// candidate pair.
//
// New gathers the host candidates before it returns. LocalParameters carries
// all of them and OnLocalCandidate is never called.
//
// Packet.Received is taken when the mux reads the packet from the socket.
// Packet.ECN is the codepoint of the received IP packet and WriteRTP sends
// with its ecn argument, both only if Mux.ECNSupported reports true. Otherwise
// Packet.ECN is ECNNotECT and WriteRTP ignores ecn.
func New(cfg Config) (*Conn, error) {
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
		Logger:          log,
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
	t := &Conn{
		log:  log,
		ice:  it,
		cert: cert,
		sock: cfg.Mux.sock,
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
	meta sock.Meta
}

// Conn is one bundled ICE, DTLS and SRTP connection.
//
// The application puts LocalParameters into its SDP, calls Start with the
// remote side's parameters and the local DTLS role after the offer/answer
// exchange, and trickles candidates in both directions. Packets passed to and
// from the Conn are plaintext RTP and RTCP, SRTP protection happens inside it.
//
// Callbacks may run on any goroutine. Setting a callback replaces the
// previous one.
type Conn struct {
	log    *slog.Logger
	ice    *ice.Lite
	cert   *Certificate
	sock   *sock.Conn
	strip  *sock.StripConn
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
	dtls    *dtls.Session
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

// LocalParameters returns the ICE and DTLS parameters of this side.
func (t *Conn) LocalParameters() Parameters {
	p := t.local
	p.Fingerprints = slices.Clone(p.Fingerprints)
	p.Candidates = slices.Clone(p.Candidates)
	return p
}

// Start begins connecting to the remote side, taking role in the DTLS handshake.
func (t *Conn) Start(remote Parameters, role DTLSRole) error {
	if remote.ICEUfrag == "" || remote.ICEPassword == "" {
		return errors.New("transport: remote parameters lack ICE credentials")
	}
	if len(remote.Fingerprints) == 0 {
		return errors.New("transport: remote parameters lack a fingerprint")
	}
	if role != DTLSServer && role != DTLSClient {
		return fmt.Errorf("transport: invalid DTLS role %d", role)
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
	go t.run(fps, role)
	return nil
}

// AddRemoteCandidate adds a trickled a=candidate value of the remote side.
// An empty string marks the end of remote candidates.
func (t *Conn) AddRemoteCandidate(candidate string) error {
	t.mu.Lock()
	closed := t.state == StateClosed
	t.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return t.ice.AddRemoteCandidate(candidate)
}

// OnLocalCandidate sets the callback for gathered local candidates. Conn
// gathers all candidates in New, so it is never called.
func (t *Conn) OnLocalCandidate(func(string)) {}

// OnStateChange sets the callback for connection state changes.
func (t *Conn) OnStateChange(h func(State)) {
	t.mu.Lock()
	t.onState = h
	t.mu.Unlock()
}

// OnRTP sets the callback for received, decrypted RTP packets.
func (t *Conn) OnRTP(h func(Packet)) {
	t.mu.Lock()
	t.onRTP = h
	t.mu.Unlock()
}

// OnRTCP sets the callback for received, decrypted compound RTCP packets.
func (t *Conn) OnRTCP(h func(Packet)) {
	t.mu.Lock()
	t.onRTCP = h
	t.mu.Unlock()
}

// WriteRTP protects and sends one marshaled RTP packet with codepoint ecn
// and returns the time it was handed to the socket.
func (t *Conn) WriteRTP(pkt []byte, ecn ECN) (sent time.Time, err error) {
	return t.write(pkt, (*srtp.Context).EncryptRTP, ecn)
}

// WriteRTCP protects and sends one marshaled compound RTCP packet.
func (t *Conn) WriteRTCP(pkt []byte) error {
	_, err := t.write(pkt, (*srtp.Context).EncryptRTCP, ECNNotECT)
	return err
}

func (t *Conn) write(pkt []byte, encrypt func(*srtp.Context, []byte, []byte) ([]byte, error), ecn ECN) (time.Time, error) {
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
	if err := t.sock.WithECN(conn.RemoteAddr(), uint8(ecn&0x3), func() error {
		_, err := conn.Write(enc)
		return err
	}); err != nil {
		return time.Time{}, err
	}
	return time.Now(), nil
}

// Close shuts the connection down and moves it to StateClosed.
func (t *Conn) Close() error {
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
func (t *Conn) setState(s State) {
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
func (t *Conn) fail(stage string, err error) {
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

func (t *Conn) teardown() {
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

func (t *Conn) onICEState(s ice.State) {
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
func (t *Conn) run(remoteFingerprints []string, role DTLSRole) {
	ctx, cancel := context.WithTimeout(t.ctx, connectTimeout)
	defer cancel()
	conn, err := t.ice.Conn(ctx)
	if err != nil {
		t.fail("ICE", err)
		return
	}
	t.strip = sock.NewStripConn(conn)
	dm := demux.NewHandler(t.strip, t.handle, demux.KindDTLS)
	t.mu.Lock()
	if terminal(t.state) {
		t.mu.Unlock()
		_ = dm.Close()
		return
	}
	t.dm = dm
	t.mu.Unlock()

	handshake := dtls.Accept
	if role == DTLSClient {
		handshake = dtls.Dial
	}
	d, err := handshake(ctx, dm.Endpoint(demux.KindDTLS), dtls.Config{
		Certificate:        t.cert.c,
		RemoteFingerprints: remoteFingerprints,
		Logger:             t.log,
	})
	if err != nil {
		t.fail("DTLS", err)
		return
	}
	keys, err := srtp.New(d, d.SRTPProtectionProfile(), role == DTLSClient)
	if err != nil {
		_ = d.Close()
		t.fail("SRTP", err)
		return
	}
	t.log.Debug("DTLS connected", "role", role, "srtp_profile", fmt.Sprintf("%#04x", d.SRTPProtectionProfile()))

	// Enable writes before invoking callbacks for queued packets.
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

	t.rxMu.Lock()
	t.rx = keys
	for _, p := range t.pending {
		t.deliver(p.kind, p.data, p.meta)
	}
	t.pending = nil
	t.rxMu.Unlock()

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
func (t *Conn) handle(kind demux.Kind, b []byte, _ time.Time) {
	if kind != demux.KindRTP && kind != demux.KindRTCP {
		return
	}
	meta := t.strip.Meta()
	t.rxMu.Lock()
	defer t.rxMu.Unlock()
	if t.rx == nil {
		if len(t.pending) < maxPending {
			t.pending = append(t.pending, pendingPacket{kind, bytes.Clone(b), meta})
		}
		return
	}
	t.deliver(kind, b, meta)
}

// deliver decrypts one packet and passes it to its callback. The caller holds rxMu.
func (t *Conn) deliver(kind demux.Kind, b []byte, meta sock.Meta) {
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
		h(Packet{Data: out, Received: meta.Received, ECN: ECN(meta.ECN)})
	}
}
