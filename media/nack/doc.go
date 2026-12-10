// Package nack implements the sender and receiver halves of RTP loss
// recovery with NACK (RFC 4585) and RTX (RFC 4588).
//
// History and Responder keep sent packets and answer a TransportLayerNack with
// retransmissions. Generator tracks received sequence numbers and builds
// TransportLayerNack feedback. DecapsulateRTX turns a received RTX packet back
// into the original packet.
//
// Nothing here starts goroutines or reads a clock. Callers pass the current
// time to every call and decide when to send the results.
package nack
