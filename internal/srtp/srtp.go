// Package srtp wraps pion/srtp sessions keyed from a DTLS-SRTP handshake.
package srtp

import (
	"errors"
	"net"

	"github.com/pion/logging"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
)

// KeyingMaterialExporter exports keying material from a DTLS association.
type KeyingMaterialExporter = srtp.KeyingMaterialExporter

// Session decrypts inbound SRTP and SRTCP of one transport.
type Session interface {
	// AcceptRTP returns the next inbound RTP stream.
	AcceptRTP() (RTPReader, error)
	// AcceptRTCP returns the next inbound RTCP stream.
	AcceptRTCP() (RTCPReader, error)
	Close() error
}

// RTPReader reads decrypted RTP packets of one SSRC.
type RTPReader interface {
	SSRC() uint32
	ReadRTP(b []byte) (int, *rtp.Header, error)
	Close() error
}

// RTCPReader reads decrypted RTCP packets of one SSRC.
type RTCPReader interface {
	SSRC() uint32
	Read(b []byte) (int, error)
	Close() error
}

// Config configures a Session.
type Config struct {
	Keys KeyingMaterialExporter
	// Profile is the IANA SRTP protection profile negotiated by DTLS.
	Profile uint16
	// IsClient is true when the local side was the DTLS client.
	IsClient bool
	// RTP and RTCP carry the SRTP and SRTCP packets of the transport.
	RTP, RTCP     net.Conn
	LoggerFactory logging.LoggerFactory
}

type session struct {
	rtp  *srtp.SessionSRTP
	rtcp *srtp.SessionSRTCP
}

// New derives the SRTP keys (RFC 5764) and starts the SRTP and SRTCP sessions.
func New(cfg Config) (Session, error) {
	if cfg.Keys == nil || cfg.RTP == nil || cfg.RTCP == nil {
		return nil, errors.New("srtp: incomplete config")
	}
	newConfig := func() (*srtp.Config, error) {
		c := &srtp.Config{Profile: srtp.ProtectionProfile(cfg.Profile), LoggerFactory: cfg.LoggerFactory}
		if err := c.ExtractSessionKeysFromDTLS(cfg.Keys, cfg.IsClient); err != nil {
			return nil, err
		}
		return c, nil
	}
	rtpConfig, err := newConfig()
	if err != nil {
		return nil, err
	}
	rtcpConfig, err := newConfig()
	if err != nil {
		return nil, err
	}
	rtpSession, err := srtp.NewSessionSRTP(cfg.RTP, rtpConfig)
	if err != nil {
		return nil, err
	}
	rtcpSession, err := srtp.NewSessionSRTCP(cfg.RTCP, rtcpConfig)
	if err != nil {
		_ = rtpSession.Close()
		return nil, err
	}
	return &session{rtp: rtpSession, rtcp: rtcpSession}, nil
}

func (s *session) AcceptRTP() (RTPReader, error) {
	r, _, err := s.rtp.AcceptStream()
	if err != nil {
		return nil, err
	}
	return rtpReader{r}, nil
}

func (s *session) AcceptRTCP() (RTCPReader, error) {
	r, _, err := s.rtcp.AcceptStream()
	if err != nil {
		return nil, err
	}
	return rtcpReader{r}, nil
}

func (s *session) Close() error {
	return errors.Join(s.rtp.Close(), s.rtcp.Close())
}

type rtpReader struct{ *srtp.ReadStreamSRTP }

func (r rtpReader) SSRC() uint32 { return r.GetSSRC() }

type rtcpReader struct{ *srtp.ReadStreamSRTCP }

func (r rtcpReader) SSRC() uint32 { return r.GetSSRC() }
