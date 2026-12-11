package transport

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestPipe(t *testing.T) {
	a, b := Pipe()
	defer a.Close()

	states := make(chan State, 8)
	a.OnStateChange(func(s State) { states <- s })
	rtp := make(chan Packet, 1)
	rtcp := make(chan Packet, 1)
	b.OnRTP(func(p Packet) { rtp <- p })
	b.OnRTCP(func(p Packet) { rtcp <- p })

	if _, err := a.WriteRTP([]byte{1}, ECNNotECT); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("WriteRTP before Start: got %v, want ErrNotConnected", err)
	}
	if err := a.Start(b.LocalParameters(), DTLSServer); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(a.LocalParameters(), DTLSClient); err != nil {
		t.Fatal(err)
	}
	for _, want := range []State{StateConnecting, StateConnected} {
		if got := <-states; got != want {
			t.Fatalf("state: got %v, want %v", got, want)
		}
	}

	sent, err := a.WriteRTP([]byte{1, 2}, ECNECT1)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.WriteRTCP([]byte{3}); err != nil {
		t.Fatal(err)
	}
	got := expect(t, rtp, []byte{1, 2})
	if got.ECN != ECNECT1 {
		t.Fatalf("RTP ECN: got %v, want ECT(1)", got.ECN)
	}
	if got.Received.Before(sent) {
		t.Fatalf("RTP received %v before sent %v", got.Received, sent)
	}
	if got := expect(t, rtcp, []byte{3}); got.ECN != ECNNotECT {
		t.Fatalf("RTCP ECN: got %v, want Not-ECT", got.ECN)
	}

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if got := <-states; got != StateClosed {
		t.Fatalf("state after peer Close: got %v, want closed", got)
	}
	if _, err := a.WriteRTP([]byte{1}, ECNNotECT); !errors.Is(err, ErrClosed) {
		t.Fatalf("WriteRTP after Close: got %v, want ErrClosed", err)
	}
}

func TestPipeRoles(t *testing.T) {
	for _, tc := range []struct {
		a, b DTLSRole
		want State
	}{
		{DTLSClient, DTLSServer, StateConnected},
		{DTLSServer, DTLSClient, StateConnected},
		{DTLSServer, DTLSServer, StateFailed},
		{DTLSClient, DTLSClient, StateFailed},
	} {
		t.Run(tc.a.String()+"-"+tc.b.String(), func(t *testing.T) {
			a, b := Pipe()
			defer a.Close()
			states := make(chan State, 8)
			b.OnStateChange(func(s State) { states <- s })
			if err := a.Start(b.LocalParameters(), tc.a); err != nil {
				t.Fatal(err)
			}
			if err := b.Start(a.LocalParameters(), tc.b); err != nil {
				t.Fatal(err)
			}
			if got := <-states; got != tc.want {
				t.Fatalf("state: got %v, want %v", got, tc.want)
			}
		})
	}
}

func expect(t *testing.T, ch <-chan Packet, want []byte) Packet {
	t.Helper()
	select {
	case got := <-ch:
		if !bytes.Equal(got.Data, want) {
			t.Fatalf("got %v, want %v", got.Data, want)
		}
		return got
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for packet")
	}
	return Packet{}
}
