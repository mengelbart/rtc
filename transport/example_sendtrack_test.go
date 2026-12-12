package transport_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/registry"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/keyframe"
	"github.com/mengelbart/webrtc-go/media/pacer"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// Payload type, header extension id and SSRC of the offer. The
// application picks its own SSRC, sequence numbers and timestamps.
const (
	sendVP8PT         = 96
	sendTransportCCID = 2
	sendVideoSSRC     = 0x5eed
)

// sender is a server-offered Conn that sends one VP8 track to a client.
type sender struct {
	Conn  *transport.Conn
	Pacer *pacer.Pacer
}

// sendTrack creates a Conn, offers one sendonly VP8 track and starts the Conn
// with the client's answer. exchange sends the offer over the application's
// signaling and returns the answer. onKeyframe is called for each PLI or FIR
// of the client. The pacer sends enqueued packets until ctx is done.
func sendTrack(ctx context.Context, cfg transport.Config, exchange func(offer string) (string, error), onKeyframe func()) (_ *sender, err error) {
	conn, err := transport.New(cfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()
	local := jsep.Local{
		Transport: conn.LocalParameters(),
		Media: []jsep.Media{{
			Mid:       "0",
			Kind:      jsep.KindVideo,
			Direction: jsep.DirectionSendOnly,
			MSID:      []string{"stream", "video"},
			Codecs: []jsep.Codec{{
				PayloadType: sendVP8PT, Name: "VP8", ClockRate: 90000,
				Feedback: []string{jsep.FeedbackTransportCC, jsep.FeedbackPLI, jsep.FeedbackFIR},
			}},
			HeaderExtensions: []jsep.HeaderExtension{{ID: sendTransportCCID, URI: jsep.ExtTransportCC}},
			SSRCs:            []jsep.SSRC{{SSRC: sendVideoSSRC, CNAME: "example", MSID: "stream video"}},
		}},
	}
	offer, err := jsep.Offer(local)
	if err != nil {
		return nil, err
	}
	raw, err := exchange(offer)
	if err != nil {
		return nil, err
	}
	answer, err := jsep.Parse(raw)
	if err != nil {
		return nil, err
	}
	if err := jsep.DefaultRules.Check(answer); err != nil {
		return nil, err
	}
	role, err := jsep.CheckAnswer(local, answer)
	if err != nil {
		return nil, err
	}
	video := answer.Sections[0]
	if video.Rejected || video.Direction == jsep.DirectionInactive {
		return nil, errors.New("client does not receive the video track")
	}

	// Without transport-cc feedback the pacer sends unpaced.
	var newController func(cca.Config) cca.Controller
	opts := pacer.Options{}
	if _, ok := video.HeaderExtensionID(jsep.ExtTransportCC); ok {
		newController = func(cfg cca.Config) cca.Controller {
			c, _ := registry.New("gcc", cfg)
			return c
		}
		opts.TransportCCExtensionID = sendTransportCCID
	}
	p := pacer.New(newController, conn.WriteRTP, opts)

	conn.OnRTCP(func(in transport.Packet) {
		pkts, err := rtcp.Unmarshal(in.Data)
		if err != nil {
			return
		}
		_ = p.HandleRTCP(pkts, in.Received)
		if slices.Contains(keyframe.Requests(pkts), sendVideoSSRC) {
			onKeyframe()
		}
	})
	// Trickled remote candidates go to conn.AddRemoteCandidate after Start.
	if err := conn.Start(answer.Transport(), role); err != nil {
		return nil, err
	}
	go func() { _ = p.Run(ctx) }()
	return &sender{Conn: conn, Pacer: p}, nil
}

// signal stands for the application's signaling: it sends an offer to the
// client and returns the client's answer.
var signal func(offer string) (answer string, err error)

// frames stands for the application's VP8 packetizer.
var frames <-chan []*rtp.Packet

// Example_sendTrack sends a VP8 track to a client, for example a browser or a
// pion/webrtc peer, over a Conn the server offers.
func Example_sendTrack() {
	mux, err := transport.ListenMux(":50000", transport.MuxConfig{})
	if err != nil {
		log.Fatal(err)
	}
	defer mux.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := sendTrack(ctx, transport.Config{Mux: mux}, signal, func() {
		fmt.Println("client asks for a keyframe")
	})
	if err != nil {
		log.Fatal(err)
	}
	defer s.Conn.Close()

	for pkts := range frames {
		for _, pkt := range pkts {
			pkt.SSRC = sendVideoSSRC
			pkt.PayloadType = sendVP8PT
			if err := s.Pacer.Enqueue(pkt); err != nil {
				log.Println(err)
			}
		}
	}
}
