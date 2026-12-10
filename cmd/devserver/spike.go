package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mengelbart/webrtc-go/internal/demux"
	"github.com/mengelbart/webrtc-go/internal/dtls"
	"github.com/mengelbart/webrtc-go/internal/ice"
	"github.com/mengelbart/webrtc-go/internal/srtp"
	"github.com/pion/rtp"
)

const (
	dtlsHandshakeTimeout = 30 * time.Second
	rtpLogInterval       = time.Second
)

// spikeHandler answers publish offers with an ICE-lite, DTLS passive transport on the shared mux
// and logs the decrypted RTP it receives.
type spikeHandler struct {
	log  *slog.Logger
	ice  ice.Config
	cert *dtls.Certificate
	// onRTP, if set, is called for every decrypted RTP packet.
	onRTP func(hdr *rtp.Header, size int)

	mu       sync.Mutex
	sessions map[string]*spikeSession
}

type spikeSession struct {
	transport ice.Transport
	cancel    context.CancelFunc
}

func (s *spikeSession) close() {
	s.cancel()
	_ = s.transport.Close()
}

func newSpikeHandler(log *slog.Logger, cfg ice.Config, cert *dtls.Certificate) *spikeHandler {
	return &spikeHandler{log: log, ice: cfg, cert: cert, sessions: map[string]*spikeSession{}}
}

func (h *spikeHandler) Connect(Peer) {}

func (h *spikeHandler) Disconnect(p Peer) {
	h.mu.Lock()
	s := h.sessions[p.ID()]
	delete(h.sessions, p.ID())
	h.mu.Unlock()
	if s != nil {
		s.close()
	}
}

func (h *spikeHandler) Handle(p Peer, m Message) error {
	log := h.log.With("peer", p.ID())
	switch m.Type {
	case TypePublishOffer:
		return h.handlePublishOffer(p, m.SDP, log)
	case TypeCandidate:
		if m.Target != TargetPublish || m.Candidate == nil {
			return nil
		}
		h.mu.Lock()
		s := h.sessions[p.ID()]
		h.mu.Unlock()
		if s == nil {
			return fmt.Errorf("candidate before publish-offer")
		}
		log.Debug("remote candidate", "candidate", m.Candidate.Candidate)
		return s.transport.AddRemoteCandidate(m.Candidate.Candidate)
	case TypeSubscribeAnswer:
		log.Info("ignoring subscribe-answer")
		return nil
	default:
		return fmt.Errorf("unexpected message type %q", m.Type)
	}
}

func (h *spikeHandler) handlePublishOffer(p Peer, raw string, log *slog.Logger) error {
	log.Debug("publish offer\n" + raw)
	o, err := parseOffer(raw)
	if err != nil {
		return err
	}
	log.Info("publish offer", "media", len(o.Media), "ufrag", o.ICE.Ufrag)
	t, err := ice.NewLite(h.ice)
	if err != nil {
		return err
	}
	t.OnStateChange(func(s ice.State) { log.Info("ICE state", "state", s) })
	if err := t.Start(o.ICE); err != nil {
		_ = t.Close()
		return err
	}
	answer, err := buildAnswer(o, answerParams{
		ICE:         t.LocalCredentials(),
		Candidates:  t.LocalCandidates(),
		Fingerprint: h.cert.Fingerprint(),
	})
	if err != nil {
		_ = t.Close()
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &spikeSession{transport: t, cancel: cancel}
	h.mu.Lock()
	old := h.sessions[p.ID()]
	h.sessions[p.ID()] = s
	h.mu.Unlock()
	if old != nil {
		old.close()
	}

	log.Debug("publish answer\n" + answer)
	if err := p.Send(Message{Type: TypePublishAnswer, SDP: answer}); err != nil {
		return err
	}
	go h.run(ctx, s, o.Fingerprint, log)
	return nil
}

func (h *spikeHandler) run(ctx context.Context, s *spikeSession, remoteFingerprint string, log *slog.Logger) {
	conn, err := s.transport.Conn(ctx)
	if err != nil {
		log.Warn("ICE did not connect", "err", err)
		return
	}
	log.Info("ICE connected", "local", conn.LocalAddr(), "remote", conn.RemoteAddr())

	dm := demux.New(conn, demux.KindDTLS, demux.KindRTP, demux.KindRTCP)
	defer dm.Close()

	hctx, cancel := context.WithTimeout(ctx, dtlsHandshakeTimeout)
	d, err := dtls.Accept(hctx, dm.Endpoint(demux.KindDTLS), dtls.Config{
		Certificate:       h.cert,
		RemoteFingerprint: remoteFingerprint,
	})
	cancel()
	if err != nil {
		log.Warn("DTLS failed", "err", err)
		return
	}
	defer d.Close()

	sess, err := srtp.New(srtp.Config{
		Keys:    d,
		Profile: d.SRTPProtectionProfile(),
		RTP:     dm.Endpoint(demux.KindRTP),
		RTCP:    dm.Endpoint(demux.KindRTCP),
	})
	if err != nil {
		log.Warn("SRTP setup failed", "err", err)
		return
	}
	defer sess.Close()
	log.Info("DTLS connected", "srtp_profile", fmt.Sprintf("%#04x", d.SRTPProtectionProfile()))

	go func() {
		for {
			r, err := sess.AcceptRTP()
			if err != nil {
				return
			}
			go h.readRTP(r, log)
		}
	}()
	go func() {
		for {
			r, err := sess.AcceptRTCP()
			if err != nil {
				return
			}
			go readRTCP(r, log)
		}
	}()

	select {
	case <-ctx.Done():
	case <-dm.Done():
	}
	log.Info("transport closed")
}

// readRTP logs the packets of one stream, at most one line per rtpLogInterval.
func (h *spikeHandler) readRTP(r srtp.RTPReader, log *slog.Logger) {
	log = log.With("ssrc", r.SSRC())
	log.Info("new RTP stream")
	buf := make([]byte, 1500)
	var last time.Time
	packets := 0
	for {
		n, hdr, err := r.ReadRTP(buf)
		if err != nil {
			return
		}
		if h.onRTP != nil {
			h.onRTP(hdr, n)
		}
		packets++
		if now := time.Now(); now.Sub(last) >= rtpLogInterval {
			log.Info("RTP", "pt", hdr.PayloadType, "seq", hdr.SequenceNumber, "ts", hdr.Timestamp, "size", n, "packets", packets)
			last = now
			packets = 0
		}
	}
}

func readRTCP(r srtp.RTCPReader, log *slog.Logger) {
	log.Debug("new RTCP stream", "ssrc", r.SSRC())
	buf := make([]byte, 1500)
	for {
		if _, err := r.Read(buf); err != nil {
			return
		}
	}
}
