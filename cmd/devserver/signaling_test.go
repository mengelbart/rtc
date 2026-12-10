package main

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

type echoHandler struct {
	got chan Message
}

func (h *echoHandler) Connect(Peer)    {}
func (h *echoHandler) Disconnect(Peer) {}

func (h *echoHandler) Handle(p Peer, m Message) error {
	h.got <- m
	if m.Type != TypePublishOffer {
		return errors.New("unsupported")
	}
	return p.Send(Message{Type: TypePublishAnswer, SDP: "answer"})
}

func TestSignaling(t *testing.T) {
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		t.Fatal(err)
	}
	h := &echoHandler{got: make(chan Message, 4)}
	srv := httptest.NewServer(newMux(http.FS(static), h, slog.New(slog.DiscardHandler)))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "RTCPeerConnection") {
		t.Fatalf("unexpected page: %d", resp.StatusCode)
	}

	ws, err := websocket.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.SetDeadline(time.Now().Add(5 * time.Second))

	if err := websocket.JSON.Send(ws, Message{Type: TypePublishOffer, SDP: "offer"}); err != nil {
		t.Fatal(err)
	}
	if m := <-h.got; m.Type != TypePublishOffer || m.SDP != "offer" {
		t.Fatalf("handler got %+v", m)
	}
	var m Message
	if err := websocket.JSON.Receive(ws, &m); err != nil {
		t.Fatal(err)
	}
	if m.Type != TypePublishAnswer || m.SDP != "answer" {
		t.Fatalf("client got %+v", m)
	}

	if _, err := ws.Write([]byte(`{"type":"candidate","target":"publish","candidate":null}`)); err != nil {
		t.Fatal(err)
	}
	if m := <-h.got; m.Type != TypeCandidate || m.Candidate != nil || m.Target != TargetPublish {
		t.Fatalf("handler got %+v", m)
	}
	if err := websocket.JSON.Receive(ws, &m); err != nil {
		t.Fatal(err)
	}
	if m.Type != TypeError || m.Error == "" {
		t.Fatalf("client got %+v", m)
	}
}
