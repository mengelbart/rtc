package transport

import (
	"sync"
	"time"
)

// pipeQueueLen is the number of packets buffered per direction.
const pipeQueueLen = 256

// Pipe returns two connected in-memory Transports. Packets written to one
// end are delivered to the other in order. A packet that does not fit the
// receive queue is dropped, like a datagram.
//
// Both ends reach StateConnected once Start was called on each of them with
// different DTLS roles, and StateFailed if the roles are the same.
// Received is the write time and ECN is carried unchanged. Closing one end
// closes both. Pipe gathers no candidates.
func Pipe() (Transport, Transport) {
	p := &pipe{}
	a := newPipeEnd(p, "pipe-a")
	b := newPipeEnd(p, "pipe-b")
	a.peer, b.peer = b, a
	return a, b
}

// pipe holds the lock shared by both ends.
type pipe struct {
	mu sync.Mutex
}

type pipePacket struct {
	rtcp bool
	pkt  Packet
}

type pipeEnd struct {
	p     *pipe
	peer  *pipeEnd
	ufrag string

	// Guarded by p.mu.
	started bool
	role    DTLSRole
	state   State
	onState func(State)
	onRTP   func(Packet)
	onRTCP  func(Packet)

	queue chan pipePacket
	done  chan struct{}
}

func newPipeEnd(p *pipe, ufrag string) *pipeEnd {
	e := &pipeEnd{
		p:     p,
		ufrag: ufrag,
		queue: make(chan pipePacket, pipeQueueLen),
		done:  make(chan struct{}),
	}
	go e.deliver()
	return e
}

func (e *pipeEnd) deliver() {
	for {
		select {
		case <-e.done:
			return
		case pkt := <-e.queue:
			e.p.mu.Lock()
			h := e.onRTP
			if pkt.rtcp {
				h = e.onRTCP
			}
			e.p.mu.Unlock()
			if h != nil {
				h(pkt.pkt)
			}
		}
	}
}

// LocalParameters returns fixed ICE credentials and no fingerprints.
func (e *pipeEnd) LocalParameters() Parameters {
	return Parameters{ICEUfrag: e.ufrag, ICEPassword: e.ufrag + "-pwd"}
}

// Start marks this end started and connects both ends once the peer started.
func (e *pipeEnd) Start(_ Parameters, role DTLSRole) error {
	e.p.mu.Lock()
	if e.state == StateClosed {
		e.p.mu.Unlock()
		return ErrClosed
	}
	if e.started {
		e.p.mu.Unlock()
		return nil
	}
	e.started = true
	e.role = role
	var notify []func()
	switch {
	case e.peer.started && e.peer.role == role:
		notify = append(notify, e.setState(StateFailed), e.peer.setState(StateFailed))
	case e.peer.started:
		notify = append(notify, e.setState(StateConnected), e.peer.setState(StateConnected))
	default:
		notify = append(notify, e.setState(StateConnecting))
	}
	e.p.mu.Unlock()
	run(notify)
	return nil
}

// setState updates the state and returns the callback invocation to run
// after unlocking. The caller holds p.mu.
func (e *pipeEnd) setState(s State) func() {
	if e.state == s {
		return nil
	}
	e.state = s
	if h := e.onState; h != nil {
		return func() { h(s) }
	}
	return nil
}

func run(fs []func()) {
	for _, f := range fs {
		if f != nil {
			f()
		}
	}
}

// AddRemoteCandidate accepts and ignores the candidate.
func (e *pipeEnd) AddRemoteCandidate(string) error {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	if e.state == StateClosed {
		return ErrClosed
	}
	return nil
}

// OnLocalCandidate is a no-op, Pipe gathers no candidates.
func (e *pipeEnd) OnLocalCandidate(func(string)) {}

func (e *pipeEnd) OnStateChange(h func(State)) {
	e.p.mu.Lock()
	e.onState = h
	e.p.mu.Unlock()
}

func (e *pipeEnd) OnRTP(h func(Packet)) {
	e.p.mu.Lock()
	e.onRTP = h
	e.p.mu.Unlock()
}

func (e *pipeEnd) OnRTCP(h func(Packet)) {
	e.p.mu.Lock()
	e.onRTCP = h
	e.p.mu.Unlock()
}

func (e *pipeEnd) WriteRTP(packet []byte, ecn ECN) (time.Time, error) {
	return e.write(false, packet, ecn)
}

func (e *pipeEnd) WriteRTCP(packet []byte) error {
	_, err := e.write(true, packet, ECNNotECT)
	return err
}

func (e *pipeEnd) write(rtcp bool, data []byte, ecn ECN) (time.Time, error) {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	switch e.state {
	case StateConnected:
	case StateClosed:
		return time.Time{}, ErrClosed
	default:
		return time.Time{}, ErrNotConnected
	}
	now := time.Now()
	pkt := pipePacket{rtcp: rtcp, pkt: Packet{
		Data:     append([]byte(nil), data...),
		Received: now,
		ECN:      ecn,
	}}
	select {
	case e.peer.queue <- pkt:
	default:
	}
	return now, nil
}

// Close closes both ends.
func (e *pipeEnd) Close() error {
	e.p.mu.Lock()
	if e.state == StateClosed {
		e.p.mu.Unlock()
		return nil
	}
	notify := []func(){e.setState(StateClosed), e.peer.setState(StateClosed)}
	close(e.done)
	close(e.peer.done)
	e.p.mu.Unlock()
	run(notify)
	return nil
}
