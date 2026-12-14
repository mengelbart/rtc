package transport_test

import (
	"net"
	"testing"
	"time"

	"github.com/mengelbart/rtc/transport"
)

type delayedReadConn struct {
	net.PacketConn
	started chan struct{}
	woken   chan struct{}
	release chan struct{}
}

func (c *delayedReadConn) ReadFrom(b []byte) (int, net.Addr, error) {
	close(c.started)
	n, addr, err := c.PacketConn.ReadFrom(b)
	close(c.woken)
	<-c.release
	return n, addr, err
}

func TestMuxCloseReleasesBorrowedSocket(t *testing.T) {
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	conn := &delayedReadConn{
		PacketConn: socket,
		started:    make(chan struct{}),
		woken:      make(chan struct{}),
		release:    make(chan struct{}),
	}
	mux, err := transport.NewMux(conn, transport.MuxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.started:
	case <-time.After(timeout):
		close(conn.release)
		t.Fatal("mux did not start reading")
	}

	closed := make(chan error, 1)
	go func() { closed <- mux.Close() }()
	select {
	case <-conn.woken:
	case <-time.After(timeout):
		close(conn.release)
		t.Fatal("close did not wake the socket read")
	}
	select {
	case err := <-closed:
		close(conn.release)
		t.Fatalf("close returned while the socket read was still unwinding: %v", err)
	case <-time.After(50 * time.Millisecond):
		close(conn.release)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(timeout):
		t.Fatal("close did not finish after releasing the read")
	}

	if err := socket.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := socket.WriteTo([]byte("reused"), socket.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	var buf [32]byte
	n, _, err := socket.ReadFrom(buf[:])
	if err != nil {
		t.Fatal(err)
	}
	if got := string(buf[:n]); got != "reused" {
		t.Fatalf("read %q after close, want %q", got, "reused")
	}
}

func TestMuxCloseAfterSocketClose(t *testing.T) {
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := transport.NewMux(socket, transport.MuxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	if err := mux.Close(); err != nil {
		t.Fatal(err)
	}
}
