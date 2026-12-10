// Package srtp wraps pion/srtp contexts keyed from a DTLS-SRTP handshake.
package srtp

import (
	"errors"
	"sync"

	"github.com/pion/srtp/v3"
)

// KeyingMaterialExporter exports keying material from a DTLS association.
type KeyingMaterialExporter interface {
	ExportKeyingMaterial(label string, context []byte, length int) ([]byte, error)
}

// replayWindow is the replay protection window for inbound SRTP and SRTCP.
const replayWindow = 64

// Context protects outbound and unprotects inbound packets of one transport.
// Encryption and decryption may run concurrently with each other.
type Context struct {
	txMu sync.Mutex
	tx   *srtp.Context

	rxMu sync.Mutex
	rx   *srtp.Context
}

// New derives the SRTP keys (RFC 5764) for the negotiated IANA protection profile.
// isClient is true when the local side was the DTLS client.
func New(keys KeyingMaterialExporter, profile uint16, isClient bool) (*Context, error) {
	if keys == nil {
		return nil, errors.New("srtp: no keying material")
	}
	cfg := srtp.Config{Profile: srtp.ProtectionProfile(profile)}
	if err := cfg.ExtractSessionKeysFromDTLS(keys, isClient); err != nil {
		return nil, err
	}
	tx, err := srtp.CreateContext(cfg.Keys.LocalMasterKey, cfg.Keys.LocalMasterSalt, cfg.Profile)
	if err != nil {
		return nil, err
	}
	rx, err := srtp.CreateContext(cfg.Keys.RemoteMasterKey, cfg.Keys.RemoteMasterSalt, cfg.Profile,
		srtp.SRTPReplayProtection(replayWindow), srtp.SRTCPReplayProtection(replayWindow))
	if err != nil {
		return nil, err
	}
	return &Context{tx: tx, rx: rx}, nil
}

// EncryptRTP protects a marshaled RTP packet into dst, growing it if needed.
func (c *Context) EncryptRTP(dst, pkt []byte) ([]byte, error) {
	c.txMu.Lock()
	defer c.txMu.Unlock()
	return c.tx.EncryptRTP(dst, pkt, nil)
}

// EncryptRTCP protects a marshaled compound RTCP packet into dst, growing it if needed.
func (c *Context) EncryptRTCP(dst, pkt []byte) ([]byte, error) {
	c.txMu.Lock()
	defer c.txMu.Unlock()
	return c.tx.EncryptRTCP(dst, pkt, nil)
}

// DecryptRTP unprotects an SRTP packet into dst, growing it if needed.
func (c *Context) DecryptRTP(dst, pkt []byte) ([]byte, error) {
	c.rxMu.Lock()
	defer c.rxMu.Unlock()
	return c.rx.DecryptRTP(dst, pkt, nil)
}

// DecryptRTCP unprotects an SRTCP packet into dst, growing it if needed.
func (c *Context) DecryptRTCP(dst, pkt []byte) ([]byte, error) {
	c.rxMu.Lock()
	defer c.rxMu.Unlock()
	return c.rx.DecryptRTCP(dst, pkt, nil)
}
