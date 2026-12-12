package main

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mengelbart/cca/rtpcc"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/rtp"
)

// sfu is the reference SFU: a single room in which every client's published tracks are forwarded
// to all other clients. Each client has an ICE-lite publisher transport it offers and a subscriber
// transport the server offers.
type sfu struct {
	log          *slog.Logger
	newTransport func(*slog.Logger) (transportConn, error)
	// newController creates the congestion controller of a subscriber, nil sends unpaced.
	newController rtpcc.NewControllerFunc
	// onRTP, if set, is called for every decrypted publisher RTP packet.
	onRTP func(hdr *rtp.Header, size int)

	// mu guards clients and serializes joins and leaves.
	mu      sync.Mutex
	clients map[string]*client
}

// transportConn is the part of *transport.Conn the SFU uses, so tests can run it over a simulated link.
type transportConn interface {
	LocalParameters() transport.Parameters
	Start(remote transport.Parameters, role transport.DTLSRole) error
	AddRemoteCandidate(candidate string) error
	OnStateChange(func(transport.State))
	OnRTP(func(transport.Packet))
	OnRTCP(func(transport.Packet))
	WriteRTP(packet []byte, ecn transport.ECN) (time.Time, error)
	WriteRTCP(packet []byte) error
	Close() error
}

// client holds the publisher and subscriber of one signaling peer.
type client struct {
	pub *publisher
	sub *subscriber
}

func (c *client) close() {
	c.pub.close()
	c.sub.close()
}

func newSFU(log *slog.Logger, newTransport func(*slog.Logger) (transportConn, error), ctrl rtpcc.NewControllerFunc) *sfu {
	return &sfu{log: log, newTransport: newTransport, newController: ctrl, clients: map[string]*client{}}
}

func (s *sfu) Connect(Peer) {}

func (s *sfu) Disconnect(p Peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(p.ID())
}

func (s *sfu) client(p Peer) *client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clients[p.ID()]
}

func (s *sfu) Handle(p Peer, m Message) error {
	log := s.log.With("peer", p.ID())
	switch m.Type {
	case TypePublishOffer:
		return s.join(p, m.SDP, log)
	case TypeSubscribeAnswer:
		c := s.client(p)
		if c == nil {
			return errors.New("subscribe-answer before publish-offer")
		}
		return c.sub.handleAnswer(m.SDP)
	case TypeCandidate:
		if m.Candidate == nil {
			return nil
		}
		c := s.client(p)
		if c == nil {
			return errors.New("candidate before publish-offer")
		}
		log.Debug("remote candidate", "target", m.Target, "candidate", m.Candidate.Candidate)
		if m.Target == TargetSubscribe {
			return c.sub.addCandidate(m.Candidate.Candidate)
		}
		return c.pub.conn.t.AddRemoteCandidate(m.Candidate.Candidate)
	default:
		return fmt.Errorf("unexpected message type %q", m.Type)
	}
}

// join answers the publish offer, replacing an earlier publication of the peer, and subscribes the
// new client and the others to each other.
func (s *sfu) join(p Peer, raw string, log *slog.Logger) error {
	log.Debug("publish offer\n" + raw)
	o, err := parseOffer(raw)
	if err != nil {
		return err
	}
	log.Info("publish offer", "media", len(o.Media), "ufrag", o.Remote.ICEUfrag)

	pub := newPublisher(p.ID(), log, o)
	pub.onRTPHook = s.onRTP
	if len(pub.tracks) == 0 {
		return errors.New("offer has no sendable VP8 or Opus media")
	}
	if pub.conn, err = s.newConnection(log.With("transport", "publish")); err != nil {
		return err
	}
	pub.conn.t.OnRTP(pub.onRTP)
	answer, err := buildAnswer(o, pub.conn.t.LocalParameters())
	if err != nil {
		pub.close()
		return err
	}
	if err := pub.conn.t.Start(o.Remote, transport.DTLSServer); err != nil {
		pub.close()
		return err
	}
	go pub.run()

	subLog := log.With("transport", "subscribe")
	conn, err := s.newConnection(subLog)
	if err != nil {
		pub.close()
		return err
	}
	c := &client{pub: pub, sub: newSubscriber(subLog, p, conn, s.newController)}

	log.Debug("publish answer\n" + answer)
	if err := p.Send(Message{Type: TypePublishAnswer, SDP: answer}); err != nil {
		c.close()
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(p.ID())
	for _, other := range s.clients {
		c.sub.add(other.pub.tracks)
		other.sub.add(pub.tracks)
		other.sub.negotiate()
	}
	s.clients[p.ID()] = c
	c.sub.negotiate()
	return nil
}

// remove closes the client of id and unsubscribes the others from it. The caller holds s.mu.
func (s *sfu) remove(id string) {
	c := s.clients[id]
	if c == nil {
		return
	}
	delete(s.clients, id)
	for _, other := range s.clients {
		other.sub.remove(c.pub)
		other.sub.negotiate()
	}
	c.close()
}

func (s *sfu) newConnection(log *slog.Logger) (*connection, error) {
	t, err := s.newTransport(log)
	if err != nil {
		return nil, err
	}
	conn := &connection{t: t, ready: make(chan struct{}), closed: make(chan struct{})}
	t.OnStateChange(func(state transport.State) {
		log.Info("transport state", "state", state)
		switch state {
		case transport.StateConnected:
			conn.readyOnce.Do(func() { close(conn.ready) })
		case transport.StateFailed, transport.StateClosed:
			conn.closeOnce.Do(func() { close(conn.closed) })
		}
	})
	return conn, nil
}

// connection is one transport and its connection state.
type connection struct {
	t transportConn
	// ready is closed once the transport first reaches StateConnected.
	ready     chan struct{}
	readyOnce sync.Once
	// closed is closed once the transport failed or closed.
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *connection) isReady() bool {
	select {
	case <-c.ready:
		return true
	default:
		return false
	}
}

func (c *connection) close() {
	_ = c.t.Close()
	c.closeOnce.Do(func() { close(c.closed) })
}
