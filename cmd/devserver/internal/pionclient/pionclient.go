// Package pionclient is a test-only full-ICE client on pion/webrtc: a publisher
// connection that offers and a subscriber connection that answers server offers.
// Only test code imports it, so no library package depends on pion/webrtc.
package pionclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

// Config selects what the client publishes and how it gathers candidates.
type Config struct {
	// Simulcast lists the rids of the video encodings, lowest layer first. Empty publishes one stream.
	Simulcast []string
	// MDNS makes the client gather mDNS (.local) host candidates instead of IP addresses.
	MDNS bool
	// NoAudio publishes video only.
	NoAudio bool
	// AnswerActive makes the subscriber answer setup:active, as browsers do. Otherwise pion answers
	// an ICE-lite offer with setup:passive.
	AnswerActive bool
	// GCC makes the publisher estimate the bandwidth from the server's feedback. A simulcast layer
	// above the lowest is only sent once the estimate reaches its threshold.
	GCC bool
	// CCFB makes both connections negotiate CCFB (RFC 8888) next to transport-cc.
	CCFB bool
}

// Client holds the publisher and subscriber connections.
type Client struct {
	cfg Config
	Pub *webrtc.PeerConnection
	Sub *webrtc.PeerConnection

	// PubCandidates and SubCandidates deliver the trickled local candidates and are closed when gathering ends.
	PubCandidates chan webrtc.ICECandidateInit
	SubCandidates chan webrtc.ICECandidateInit

	audio  *webrtc.TrackLocalStaticRTP
	videos []*webrtc.TrackLocalStaticRTP
	// videoSender carries all video encodings.
	videoSender *webrtc.RTPSender
	// bwe estimates the publisher bandwidth, nil without Config.GCC.
	bwe cc.BandwidthEstimator

	sent     [2]atomic.Int64
	received [2]atomic.Int64
	// layers counts the received video packets by the simulcast layer of the sender.
	layers [3]atomic.Int64

	closeOnce sync.Once
	stop      chan struct{}
	wg        sync.WaitGroup
}

// Media kinds counted by Sent and Received.
const (
	Audio = iota
	Video
)

// InitialBitrate is the bandwidth estimate a GCC publisher starts with, in bits per second.
const InitialBitrate = 150_000

// LayerThresholds are the estimates in bits per second from which a GCC publisher sends each
// simulcast layer.
var LayerThresholds = [3]int{0, 250_000, 500_000}

// layerIntervals are the packet intervals of the layers of a GCC publisher, giving 200, 200 and
// 400 kbit/s. The layers below a threshold add up to enough to raise the estimate past it.
var layerIntervals = [3]time.Duration{40 * time.Millisecond, 40 * time.Millisecond, 20 * time.Millisecond}

const gccPayloadSize = 1000

// apiOptions returns the API options of a connection. If bwe is not nil, the connection runs GCC
// and stores its estimator there.
func apiOptions(ccfb bool, bwe *cc.BandwidthEstimator) ([]func(*webrtc.API), error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	ir := &interceptor.Registry{}
	if bwe != nil {
		if err := addGCC(m, ir, bwe); err != nil {
			return nil, err
		}
	}
	if ccfb {
		if err := webrtc.ConfigureCongestionControlFeedback(m, ir); err != nil {
			return nil, err
		}
	}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return nil, err
	}
	return []func(*webrtc.API){webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir)}, nil
}

func addGCC(m *webrtc.MediaEngine, ir *interceptor.Registry, bwe *cc.BandwidthEstimator) error {
	factory, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(gcc.SendSideBWEInitialBitrate(InitialBitrate), gcc.SendSideBWEPacer(gcc.NewNoOpPacer()))
	})
	if err != nil {
		return err
	}
	factory.OnNewPeerConnection(func(_ string, e cc.BandwidthEstimator) { *bwe = e })
	ir.Add(factory)
	return webrtc.ConfigureTWCCHeaderExtensionSender(m, ir)
}

func newPC(cfg Config, out chan<- webrtc.ICECandidateInit, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, error) {
	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	se.SetInterfaceFilter(func(name string) bool {
		ifc, err := net.InterfaceByName(name)
		return err == nil && ifc.Flags&net.FlagLoopback != 0
	})
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	mode := ice.MulticastDNSModeDisabled
	if cfg.MDNS {
		mode = ice.MulticastDNSModeQueryAndGather
	}
	se.SetICEMulticastDNSMode(mode)
	if cfg.AnswerActive {
		if err := se.SetAnsweringDTLSRole(webrtc.DTLSRoleClient); err != nil {
			return nil, err
		}
	}
	pc, err := webrtc.NewAPI(append(opts, webrtc.WithSettingEngine(se))...).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			close(out)
			return
		}
		out <- c.ToJSON()
	})
	return pc, nil
}

// New creates both connections and the local tracks.
func New(cfg Config) (*Client, error) {
	c := &Client{
		cfg:           cfg,
		PubCandidates: make(chan webrtc.ICECandidateInit, 64),
		SubCandidates: make(chan webrtc.ICECandidateInit, 64),
		stop:          make(chan struct{}),
	}
	var bwe *cc.BandwidthEstimator
	if cfg.GCC {
		bwe = &c.bwe
	}
	pubOpts, err := apiOptions(cfg.CCFB, bwe)
	if err != nil {
		return nil, err
	}
	subOpts, err := apiOptions(cfg.CCFB, nil)
	if err != nil {
		return nil, err
	}
	if c.Pub, err = newPC(cfg, c.PubCandidates, pubOpts...); err != nil {
		return nil, err
	}
	if c.Sub, err = newPC(cfg, c.SubCandidates, subOpts...); err != nil {
		_ = c.Pub.Close()
		return nil, err
	}
	c.Sub.OnTrack(c.onTrack)
	if err := c.addTracks(); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) addTracks() error {
	if !c.cfg.NoAudio {
		a, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "pion")
		if err != nil {
			return err
		}
		if _, err := c.Pub.AddTrack(a); err != nil {
			return err
		}
		c.audio = a
	}
	vp8 := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}
	if len(c.cfg.Simulcast) == 0 {
		v, err := webrtc.NewTrackLocalStaticRTP(vp8, "video", "pion")
		if err != nil {
			return err
		}
		if c.videoSender, err = c.Pub.AddTrack(v); err != nil {
			return err
		}
		c.videos = []*webrtc.TrackLocalStaticRTP{v}
		return nil
	}
	for i, rid := range c.cfg.Simulcast {
		v, err := webrtc.NewTrackLocalStaticRTP(vp8, "video", "pion", webrtc.WithRTPStreamID(rid))
		if err != nil {
			return err
		}
		if i == 0 {
			if c.videoSender, err = c.Pub.AddTrack(v); err != nil {
				return err
			}
		} else if err := c.videoSender.AddEncoding(v); err != nil {
			return err
		}
		c.videos = append(c.videos, v)
	}
	return nil
}

// Offer returns the publisher offer and starts ICE gathering.
func (c *Client) Offer() (string, error) {
	o, err := c.Pub.CreateOffer(nil)
	if err != nil {
		return "", err
	}
	if err := c.Pub.SetLocalDescription(o); err != nil {
		return "", err
	}
	return c.Pub.LocalDescription().SDP, nil
}

// SetPublishAnswer applies the server's answer to the publisher offer.
func (c *Client) SetPublishAnswer(sdp string) error {
	return c.Pub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp})
}

// Answer applies a server offer on the subscriber connection and returns the answer.
func (c *Client) Answer(offer string) (string, error) {
	if err := c.Sub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", err
	}
	a, err := c.Sub.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	if err := c.Sub.SetLocalDescription(a); err != nil {
		return "", err
	}
	return c.Sub.LocalDescription().SDP, nil
}

// Connected waits until both connections report connected.
func (c *Client) Connected(ctx context.Context) error {
	for _, pc := range []*webrtc.PeerConnection{c.Pub, c.Sub} {
		if err := waitConnected(ctx, pc); err != nil {
			return err
		}
	}
	return nil
}

func waitConnected(ctx context.Context, pc *webrtc.PeerConnection) error {
	ch := make(chan webrtc.PeerConnectionState, 8)
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		select {
		case ch <- s:
		default:
		}
	})
	if pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
		return nil
	}
	for {
		select {
		case s := <-ch:
			switch s {
			case webrtc.PeerConnectionStateConnected:
				return nil
			case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
				return fmt.Errorf("peer connection %s", s)
			}
		case <-ctx.Done():
			return fmt.Errorf("waiting for connected, state %s: %w", pc.ConnectionState(), ctx.Err())
		}
	}
}

const payloadSize = 12

// extension is one RTP header extension set on every packet of a layer.
type extension struct {
	id      uint8
	payload []byte
}

// StartMedia sends one packet per track every 20 ms until Close. Call it once the publisher is connected.
func (c *Client) StartMedia() {
	var midID, ridID uint8
	for _, e := range c.videoSender.GetParameters().HeaderExtensions {
		switch e.URI {
		case sdp.SDESMidURI:
			midID = uint8(e.ID)
		case sdp.SDESRTPStreamIDURI:
			ridID = uint8(e.ID)
		}
	}
	for i, v := range c.videos {
		var exts []extension
		if len(c.cfg.Simulcast) > 0 {
			exts = []extension{
				{id: midID, payload: []byte(c.videoMid())},
				{id: ridID, payload: []byte(v.RID())},
			}
		}
		s := stream{track: v, kind: Video, pt: 96, step: 90000 / 50, layer: uint8(i), exts: exts, interval: 20 * time.Millisecond, size: payloadSize}
		if c.bwe != nil {
			s.interval, s.size, s.minBitrate = layerIntervals[i], gccPayloadSize, LayerThresholds[i]
			s.step = uint32(90 * s.interval.Milliseconds())
		}
		c.send(s)
	}
	if c.audio != nil {
		c.send(stream{track: c.audio, kind: Audio, pt: 111, step: 48000 / 50, interval: 20 * time.Millisecond, size: payloadSize})
	}
	c.readRTCP()
}

// TargetBitrate returns the publisher bandwidth estimate in bits per second, zero without Config.GCC.
func (c *Client) TargetBitrate() int {
	if c.bwe == nil {
		return 0
	}
	return c.bwe.GetTargetBitrate()
}

// readRTCP drains the publisher senders, which feeds the received feedback to the estimator.
func (c *Client) readRTCP() {
	if c.bwe == nil {
		return
	}
	for _, sender := range c.Pub.GetSenders() {
		for _, e := range sender.GetParameters().Encodings {
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				for {
					var err error
					if e.RID == "" {
						_, _, err = sender.ReadRTCP()
					} else {
						_, _, err = sender.ReadSimulcastRTCP(e.RID)
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}
}

// videoMid returns the mid of the video transceiver.
func (c *Client) videoMid() string {
	for _, t := range c.Pub.GetTransceivers() {
		if t.Sender() == c.videoSender {
			return t.Mid()
		}
	}
	return ""
}

// stream describes the packets written to one publisher track.
type stream struct {
	track *webrtc.TrackLocalStaticRTP
	kind  int
	pt    uint8
	// step is the RTP timestamp increment per packet.
	step     uint32
	layer    uint8
	exts     []extension
	interval time.Duration
	size     int
	// minBitrate is the estimate below which nothing is sent.
	minBitrate int
}

// send writes packets whose payload starts like a VP8 keyframe, followed by the layer index and a counter.
func (c *Client) send(s stream) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		tick := time.NewTicker(s.interval)
		defer tick.Stop()
		var seq uint16
		var ts uint32
		for {
			select {
			case <-c.stop:
				return
			case <-tick.C:
			}
			if c.TargetBitrate() < s.minBitrate {
				continue
			}
			payload := make([]byte, s.size)
			payload[0], payload[1], payload[2] = 0x10, 0x00, s.layer
			binary.BigEndian.PutUint32(payload[4:], uint32(seq))
			pkt := &rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: s.pt, SequenceNumber: seq, Timestamp: ts},
				Payload: payload,
			}
			for _, e := range s.exts {
				if err := pkt.SetExtension(e.id, e.payload); err != nil {
					return
				}
			}
			if err := s.track.WriteRTP(pkt); err != nil {
				if errors.Is(err, io.ErrClosedPipe) {
					return
				}
				continue
			}
			c.sent[s.kind].Add(1)
			seq++
			ts += s.step
		}
	}()
}

func (c *Client) onTrack(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
	kind := Video
	if t.Kind() == webrtc.RTPCodecTypeAudio {
		kind = Audio
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		for {
			pkt, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			c.received[kind].Add(1)
			// The layer index written by send, which assumes the SFU leaves the VP8 descriptor unchanged.
			if p := pkt.Payload; kind == Video && len(p) > 2 && int(p[2]) < len(c.layers) {
				c.layers[p[2]].Add(1)
			}
		}
	}()
}

// Sent returns the number of RTP packets written to the publisher tracks of kind.
func (c *Client) Sent(kind int) int64 { return c.sent[kind].Load() }

// Received returns the number of RTP packets read from the subscriber tracks of kind.
func (c *Client) Received(kind int) int64 { return c.received[kind].Load() }

// ReceivedLayer returns the number of video RTP packets read that the sender put in layer.
func (c *Client) ReceivedLayer(layer int) int64 { return c.layers[layer].Load() }

// Close stops the media and closes both connections.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.stop)
		err = errors.Join(c.Pub.Close(), c.Sub.Close())
		c.wg.Wait()
	})
	return err
}
