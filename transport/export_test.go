package transport

// PendingPackets reports how many packets are waiting for SRTP keys.
func (t *Conn) PendingPackets() int {
	t.rxMu.Lock()
	defer t.rxMu.Unlock()
	return len(t.pending)
}
