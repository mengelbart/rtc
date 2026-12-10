package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/mengelbart/webrtc-go/internal/ice"
)

// placeholderFingerprint is a syntactically valid fingerprint that matches no certificate.
var placeholderFingerprint = "sha-256 " + strings.TrimSuffix(strings.Repeat("00:", 32), ":")

// spikeHandler answers publish offers with an ICE-lite transport on the shared mux.
type spikeHandler struct {
	log *slog.Logger
	ice ice.Config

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

func newSpikeHandler(log *slog.Logger, cfg ice.Config) *spikeHandler {
	return &spikeHandler{log: log, ice: cfg, sessions: map[string]*spikeSession{}}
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
		Fingerprint: placeholderFingerprint,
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
	go h.run(ctx, s, log)
	return nil
}

func (h *spikeHandler) run(ctx context.Context, s *spikeSession, log *slog.Logger) {
	conn, err := s.transport.Conn(ctx)
	if err != nil {
		log.Warn("ICE did not connect", "err", err)
		return
	}
	log.Info("ICE connected", "local", conn.LocalAddr(), "remote", conn.RemoteAddr())
}
