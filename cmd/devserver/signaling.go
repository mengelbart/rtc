package main

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"sync"

	"golang.org/x/net/websocket"
)

// Message types of the dev signaling protocol.
const (
	TypePublishOffer    = "publish-offer"
	TypePublishAnswer   = "publish-answer"
	TypeSubscribeOffer  = "subscribe-offer"
	TypeSubscribeAnswer = "subscribe-answer"
	TypeCandidate       = "candidate"
	TypeError           = "error"
)

// Targets of a candidate message.
const (
	TargetPublish   = "publish"
	TargetSubscribe = "subscribe"
)

// Message is one JSON signaling message.
type Message struct {
	Type      string        `json:"type"`
	SDP       string        `json:"sdp,omitempty"`
	Target    string        `json:"target,omitempty"`
	Candidate *ICECandidate `json:"candidate,omitempty"`
	Error     string        `json:"error,omitempty"`
}

// ICECandidate mirrors RTCIceCandidateInit. An empty Candidate marks the end of candidates.
type ICECandidate struct {
	Candidate        string  `json:"candidate"`
	SDPMid           *string `json:"sdpMid,omitempty"`
	SDPMLineIndex    *uint16 `json:"sdpMLineIndex,omitempty"`
	UsernameFragment *string `json:"usernameFragment,omitempty"`
}

// Peer is one connected signaling client.
type Peer interface {
	ID() string
	Send(Message) error
}

// Handler processes signaling messages. Calls for one peer are serialized.
type Handler interface {
	Connect(p Peer)
	Handle(p Peer, m Message) error
	Disconnect(p Peer)
}

type wsPeer struct {
	id   string
	conn *websocket.Conn
	mu   sync.Mutex
}

func (p *wsPeer) ID() string { return p.id }

func (p *wsPeer) Send(m Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return websocket.JSON.Send(p.conn, m)
}

// newMux returns the HTTP handler serving the static page and the WebSocket endpoint at /ws.
func newMux(static http.FileSystem, h Handler, log *slog.Logger) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(static))
	mux.Handle("/ws", websocket.Handler(func(conn *websocket.Conn) {
		serveWS(conn, h, log)
	}))
	return mux
}

func serveWS(conn *websocket.Conn, h Handler, log *slog.Logger) {
	defer conn.Close()
	p := &wsPeer{id: newID(), conn: conn}
	log = log.With("peer", p.id)
	log.Info("peer connected", "remote", conn.Request().RemoteAddr)
	h.Connect(p)
	defer func() {
		h.Disconnect(p)
		log.Info("peer disconnected")
	}()
	for {
		var m Message
		if err := websocket.JSON.Receive(conn, &m); err != nil {
			return
		}
		if err := h.Handle(p, m); err != nil {
			log.Warn("handle message", "type", m.Type, "err", err)
			if err := p.Send(Message{Type: TypeError, Error: err.Error()}); err != nil {
				return
			}
		}
	}
}

func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
