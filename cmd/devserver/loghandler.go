package main

import (
	"fmt"
	"log/slog"
)

// logHandler logs every message and answers nothing.
type logHandler struct {
	log *slog.Logger
}

func (h *logHandler) Connect(Peer) {}

func (h *logHandler) Disconnect(Peer) {}

func (h *logHandler) Handle(p Peer, m Message) error {
	log := h.log.With("peer", p.ID(), "type", m.Type)
	switch m.Type {
	case TypePublishOffer, TypeSubscribeAnswer:
		log.Info("received SDP\n" + m.SDP)
	case TypeCandidate:
		if m.Candidate == nil {
			log.Info("received end of candidates", "target", m.Target)
			return nil
		}
		log.Info("received candidate", "target", m.Target, "candidate", m.Candidate.Candidate)
	default:
		return fmt.Errorf("unexpected message type %q", m.Type)
	}
	return nil
}
