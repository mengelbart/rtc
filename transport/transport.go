// Package transport bundles WebRTC session setup: one ICE, DTLS and SRTP
// connection per Transport, carrying plaintext RTP and RTCP.
//
// Pipe provides an in-memory pair for tests without a network.
package transport

import (
	"errors"
	"time"
)

// ErrNotConnected is returned by writes before the transport is connected.
var ErrNotConnected = errors.New("transport: not connected")

// ErrClosed is returned by operations on a closed transport.
var ErrClosed = errors.New("transport: closed")

// State is the connection state of a Transport.
type State int

// Transport states.
const (
	// StateNew is the state before Start.
	StateNew State = iota
	// StateConnecting covers ICE connectivity checks and the DTLS handshake.
	StateConnecting
	// StateConnected means SRTP keys are derived and packets flow.
	StateConnected
	// StateDisconnected means consent freshness failed, the transport may recover.
	StateDisconnected
	// StateFailed is terminal after an ICE or DTLS failure.
	StateFailed
	// StateClosed is terminal after Close on either end.
	StateClosed
)

// String returns the lower-case state name.
func (s State) String() string {
	switch s {
	case StateNew:
		return "new"
	case StateConnecting:
		return "connecting"
	case StateConnected:
		return "connected"
	case StateDisconnected:
		return "disconnected"
	case StateFailed:
		return "failed"
	case StateClosed:
		return "closed"
	}
	return "unknown"
}

// DTLSRole is the local side's role in the DTLS handshake.
type DTLSRole int

// DTLS roles.
const (
	// DTLSServer waits for the remote ClientHello, for a remote a=setup:active or actpass.
	DTLSServer DTLSRole = iota
	// DTLSClient starts the handshake once ICE connects, for a remote a=setup:passive.
	DTLSClient
)

// String returns "server" or "client".
func (r DTLSRole) String() string {
	switch r {
	case DTLSServer:
		return "server"
	case DTLSClient:
		return "client"
	}
	return "unknown"
}

// Fingerprint is a DTLS certificate fingerprint as carried in a=fingerprint.
type Fingerprint struct {
	// Algorithm is the hash function name, e.g. "sha-256".
	Algorithm string
	// Value is the colon-separated upper-case hex digest.
	Value string
}

// String returns the a=fingerprint attribute value, e.g. "sha-256 AB:CD:...".
func (f Fingerprint) String() string { return f.Algorithm + " " + f.Value }

// Parameters are the ICE and DTLS parameters one side announces in SDP.
type Parameters struct {
	// ICEUfrag is the ICE username fragment (a=ice-ufrag).
	ICEUfrag string
	// ICEPassword is the ICE password (a=ice-pwd).
	ICEPassword string
	// ICELite reports whether this side is an ICE-lite agent (a=ice-lite).
	ICELite bool
	// Fingerprints are the DTLS certificate fingerprints.
	Fingerprints []Fingerprint
	// Candidates are a=candidate values known when the parameters are read.
	// Later candidates are trickled through OnLocalCandidate.
	Candidates []string
}

// ECN is the ECN codepoint of an IP packet (RFC 3168).
type ECN uint8

// ECN codepoints.
const (
	// ECNNotECT marks a packet of a transport that is not ECN-capable.
	ECNNotECT ECN = 0b00
	// ECNECT1 is ECN-capable transport codepoint 1, used by L4S.
	ECNECT1 ECN = 0b01
	// ECNECT0 is ECN-capable transport codepoint 0.
	ECNECT0 ECN = 0b10
	// ECNCE marks congestion experienced.
	ECNCE ECN = 0b11
)

// Packet is a received, decrypted RTP or RTCP packet.
type Packet struct {
	// Data is the plaintext packet, valid only until the callback returns.
	Data []byte
	// Received is the time the packet arrived at the socket.
	Received time.Time
	// ECN is the codepoint of the IP packet that carried it.
	ECN ECN
}

// Transport is one bundled ICE, DTLS and SRTP connection.
//
// The application puts LocalParameters into its SDP, calls Start with the
// remote side's parameters and the local DTLS role after the offer/answer
// exchange, and trickles
// candidates in both directions. Packets passed to and from the Transport are
// plaintext RTP and RTCP, SRTP protection happens inside it.
//
// Callbacks may run on any goroutine. Setting a callback replaces the
// previous one.
type Transport interface {
	// LocalParameters returns the ICE and DTLS parameters of this side.
	LocalParameters() Parameters
	// Start begins connecting to the remote side, taking role in the DTLS handshake.
	Start(remote Parameters, role DTLSRole) error
	// AddRemoteCandidate adds a trickled a=candidate value of the remote side.
	// An empty string marks the end of remote candidates.
	AddRemoteCandidate(candidate string) error
	// OnLocalCandidate sets the callback for gathered local candidates.
	OnLocalCandidate(func(candidate string))
	// OnStateChange sets the callback for connection state changes.
	OnStateChange(func(State))
	// OnRTP sets the callback for received, decrypted RTP packets.
	OnRTP(func(Packet))
	// OnRTCP sets the callback for received, decrypted compound RTCP packets.
	OnRTCP(func(Packet))
	// WriteRTP protects and sends one marshaled RTP packet with codepoint ecn
	// and returns the time it was handed to the socket.
	WriteRTP(packet []byte, ecn ECN) (sent time.Time, err error)
	// WriteRTCP protects and sends one marshaled compound RTCP packet.
	WriteRTCP(packet []byte) error
	// Close shuts the transport down and moves it to StateClosed.
	Close() error
}
