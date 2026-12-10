# webrtc-go

A browser-facing SFU built on Pion's transport libraries, with its own publisher/subscriber API instead of the W3C `PeerConnection` shape. The transport stays Pion's. Only the orchestration layer is ours.

Work is tracked in GitHub issues. Each issue states its dependencies and acceptance criteria.

## Goals

- Browsers (Chrome, Safari, Firefox) publish and subscribe over WebRTC.
- Non-browser clients (full-ICE `pion/webrtc`) work against the same server, for research clients and simulations.
- A small Go API built around tracks, publishers and subscribers, with no transceivers or generic offer/answer.
- Simulcast (and later SVC) with server-side layer selection.
- Congestion control and RTCP feedback good enough for production, with pluggable per-session controllers.
- Embeddable as the WebRTC layer of a larger system: application-sourced tracks, RTP taps and caller-supplied sockets.

## Non-goals (v1)

- Generic peer-to-peer WebRTC or a full W3C-compatible API.
- Server-initiated renegotiation on the publisher connection.
- Non-bundled SDP, legacy `a=ssrc`-only browsers, plan-b.
- Rewriting ICE, DTLS, SRTP or SCTP.
- Speaking non-WebRTC protocols (MoQ etc.). Bridges live in the application.

Review this list at each phase gate to avoid scope creep.

## Design decisions

| Decision | Choice | Alternative considered |
| --- | --- | --- |
| Transport libraries | Compose `pion/ice`, `dtls`, `srtp`, `sctp`, `sdp`, `rtp`, `rtcp` directly | Keep `pion/webrtc` internally behind our API |
| DTLS | `pion/dtls/v4`: DTLS 1.3, falling back to 1.2 | `dtls/v3` (DTLS 1.2 only) |
| RTP processing | Own send and receive pipeline in the session layer: pacing, transport-wide sequence numbers, feedback, NACK, keyframe requests, stats | Pion `interceptor` chains |
| Connections per client | Two: publisher (client offers), subscriber (server offers) | One connection with renegotiation |
| ICE role | Server is ICE-lite, DTLS server (passive). Clients are full ICE (browsers or `pion/webrtc`) | Full ICE agent on the server |
| Signaling | Our own protocol (WebSocket or similar), WHIP/WHEP optional later | WHIP/WHEP only |
| Codecs v1 | VP8, H.264, Opus | Add VP9/AV1 SVC later |
| Congestion control | Per-session `cca.Controller` from [`mengelbart/cca`](https://github.com/mengelbart/cca), selected by name from `cca/registry`, driven by the session layer | `cca/pion` interceptor, Pion's GCC/TWCC interceptors |
| CC feedback | transport-cc first, CCFB (RFC 8888, carries ECN) added next to it later | transport-cc only |
| Sockets | Engine accepts a caller-supplied `net.PacketConn` for the UDP mux, or opens its own | Engine always opens its own sockets |

Open questions: target scale (rooms and subscribers per node), deployment network (public IPs, TURN), and whether H.264 is required for Safari reach.

## Architecture

```
┌──────────────────────────────────────────────┐
│ Application (rooms, auth, signaling server)  │
│  e.g. mrtp: MoQ relay, protocol bridges      │
├──────────────────────────────────────────────┤
│ Session layer (this repo)                    │
│  publisher/subscriber API, SDP negotiation,  │
│  ICE→DTLS→SRTP/SCTP wiring, RTP forwarding   │
├──────────────────────────────────────────────┤
│ Pion: ice, dtls, srtp, sctp, sdp, rtp, rtcp, │
│       stun                                   │
└──────────────────────────────────────────────┘
```

The session layer is the only new code. It owns negotiation and RTP forwarding and delegates every wire protocol to Pion. Each Pion library is wrapped behind a small internal interface and its version is pinned.

The application owns rooms, auth, the signaling transport and anything that is not WebRTC. [mrtp](https://github.com/mengelbart/mrtp) v2 is the first such application: a MoQ and WebRTC relay that uses this repo as its WebRTC layer. WebRTC-to-WebRTC forwarding (SSRC, sequence and timestamp rewriting, simulcast layer switching, PLI) stays entirely inside this repo. Bridging to other protocols uses two hooks:

- **Application-sourced tracks:** the application creates a `PublishedTrack` and writes RTP into it (like Pion's `TrackLocalStaticRTP`). Subscribers subscribe to it like any client-published track. Keyframe requests that would go out as PLI to a publisher are delivered to the application through a callback instead.
- **RTP tap:** `PublishedTrack.OnRTP` sees every packet of a published track before per-subscriber rewriting.

### Congestion control

Each subscriber transport gets its own `cca.Controller`, built by a factory when the session is created. The session layer drives it through `cca/rtpcc`, without Pion's `interceptor`: it queues outgoing RTP and sends when `rtpcc` allows it. `rtpcc` assigns transport-wide sequence numbers in send order, tracks packets in flight and RTT, and feeds feedback reports into the controller. On publisher transports, the session layer generates transport-cc feedback itself with `pion/rtcp`, for the client's own bandwidth estimation. Controllers come from `cca/registry` by name (Copa and GCC today, NADA and SCReAM later). webrtc-go uses the `cca` core module (standard library only) and `cca/pion/rtcpfb` (`pion/rtcp` and `pion/rtp` only) to convert between RTCP and `rtpcc`, never `cca/pion` or `pion/interceptor`.

The controller's pacing rate (bit/s) is the bandwidth estimate that drives the `LayerPolicy` of the session's subscriptions.

### Repository layout

| Path | Contents |
| --- | --- |
| `sfu/` | Public publisher/subscriber API |
| `internal/` | Wrappers around each Pion library and other internals |
| `cmd/devserver/` | Dev signaling server and browser test page |
| `testdata/` | Recorded browser SDP offers and answers |

Run `go run ./cmd/devserver` and open http://localhost:8080 to publish camera and microphone from a browser. The default `spike` handler answers with an ICE-lite, DTLS passive transport on UDP port 50000 and logs decrypted RTP. `-handler log` only logs signaling messages. `-nat1to1` sets the advertised IPs, `-debug` logs offers and answers. Browsers allow `getUserMedia` on `localhost` or over HTTPS only.

Pion versions follow the `pion/webrtc/v5` line (`dtls/v4`, `ice/v5`, `stun/v5`), for DTLS 1.3. `ice/v5` and `stun/v5` are release candidates until v5 is released. Run `go mod download` once to build offline.

## Restricted negotiation for browsers

Browsers always speak JSEP and SDP, so the server parses and generates it, but accepts only a narrow subset and rejects the rest with a clear error. The same rules apply to non-browser clients.

**Rules the server enforces**

- One BUNDLE group, rtcp-mux required, `a=setup:passive` on the server side.
- Server is ICE-lite and sends host and optional TURN/NAT-mapped candidates. Clients do the connectivity checks.
- Fixed codec list and payload types chosen by us, with RTX/NACK, transport-wide CC and a small set of header extensions (mid, rid, repaired-rid, abs-send-time or transport-cc).
- Feedback mechanisms are a list, not a single choice, so `a=rtcp-fb` for CCFB (RFC 8888) can be offered next to `transport-cc` later.
- Simulcast via RID and `a=simulcast` on the publisher. No plan-b, no legacy SSRC-only simulcast.

**Two connections per client**

1. **Publisher:** the client creates the offer, the server answers. The server never renegotiates this one. New tracks mean a new client offer.
2. **Subscriber:** the server creates the offer when tracks are added or removed, the client answers. Because only the server offers here, there is no offer glare. Offers are serialized through a queue with one in flight at a time.

Open point: whether subscriber renegotiation is batched on a short timer. Each round trip costs latency and can drop media briefly.

**Signaling messages (minimal set)**

| Message | Direction | Payload |
| --- | --- | --- |
| `join` | client → server | room, token, client capabilities |
| `publish-offer` / `publish-answer` | client ↔ server | SDP |
| `subscribe-offer` / `subscribe-answer` | server ↔ client | SDP |
| `candidate` | both | ICE candidate (trickle) |
| `track-published` / `track-removed` | server → client | track id, kind, simulcast layers |
| `subscribe` / `unsubscribe` | client → server | track ids, preferred layer |
| `ice-restart` | both | new ICE credentials via fresh offer |

## API sketch

The API exposes tracks and sessions and hides transceivers, m-lines and signaling states. This is a starting point, not a spec.

```go
package sfu

// Engine owns shared resources: UDP mux, port range, codec config.
type Engine struct{ /* ... */ }

func New(cfg Config) (*Engine, error)

type Config struct {
    ICE          ICEConfig          // ice-lite, UDP mux, public IPs, TURN
    Codecs       []Codec            // fixed list and payload types
    Controllers  ControllerFactory  // per-transport congestion controller
    Logger       Logger
}

type ICEConfig struct {
    PacketConn net.PacketConn // optional, used for the UDP mux instead of opening sockets
    // port, public IPs, TURN ...
}

// ControllerFactory returns the constructor rtpcc uses to build the congestion controller
// for one transport of a session. Its PacingRate feeds the LayerPolicy. Nil disables congestion control.
type ControllerFactory func(session string, t TransportKind) func(cca.Config) cca.Controller

// Session = one client. Holds a publisher and a subscriber transport.
type Session struct{ /* ... */ }

func (e *Engine) NewSession(id string) *Session

// Signaling-agnostic: the caller moves SDP/candidates over its own transport.
func (s *Session) HandlePublishOffer(sdp string) (answer string, err error)
func (s *Session) HandleSubscribeAnswer(sdp string) error
func (s *Session) AddRemoteCandidate(t TransportKind, c Candidate) error

// Events
func (s *Session) OnLocalCandidate(func(TransportKind, Candidate))
func (s *Session) OnSubscribeOffer(func(sdp string))   // server-initiated
func (s *Session) OnTrack(func(*PublishedTrack))       // client published media
func (s *Session) OnState(func(State))

// Subscribing = attach a published track to this session with a layer policy.
func (s *Session) Subscribe(t *PublishedTrack, p LayerPolicy) (*Subscription, error)
func (s *Session) Unsubscribe(sub *Subscription) error

type PublishedTrack struct{ /* ... */ }
func (t *PublishedTrack) Layers() []Layer                 // simulcast / SVC
func (t *PublishedTrack) OnRTP(func(Layer, *rtp.Packet))  // tap, before per-subscriber rewriting

// Application-sourced tracks, e.g. media bridged from MoQ.
func (e *Engine) NewPublishedTrack(cfg TrackConfig) (*PublishedTrack, error)
func (t *PublishedTrack) WriteRTP(l Layer, p *rtp.Packet) error
func (t *PublishedTrack) OnKeyframeRequest(func(Layer)) // replaces PLI to a publisher

type Subscription struct{ /* ... */ }
func (s *Subscription) SetLayer(l LayerSelector)  // pin, auto, or pause
func (s *Subscription) Stats() SubStats
```

- Signaling-agnostic: methods take and return SDP strings and candidates, so WebSocket, HTTP (WHIP/WHEP-style) or gRPC all work.
- Forwarding is internal. `OnRTP` is an optional tap for recording, analysis and bridging.
- Layer selection is a replaceable policy object, driven by the subscriber transport's `BandwidthEstimator` and subscriber requests.
- Unit-testable without a network by running two `Session`s against a fake transport, or over a simulated network via `ICEConfig.PacketConn`.

## Roadmap

A phase ends only when its gate passes in real browsers (Chrome, Firefox, Safari). From phase 3 on, the gate also requires a full-ICE `pion/webrtc` client.

1. **Spike:** UDP mux plus ICE-lite, DTLS passive, SRTP keyed from the DTLS handshake, one RTP track echoed back.
2. **Negotiation:** SDP subset parser and generator, publisher answer, server-offered subscriber connection, trickle candidates.
3. **Forwarding:** per-subscriber SSRC, sequence and timestamp rewriting, RID-based simulcast, keyframe requests, NACK. Also what mrtp v2 needs to integrate WebRTC:
   - per-session `cca` controller with our own pacer and transport-cc feedback path, its pacing rate driving the `LayerPolicy`
   - caller-supplied `net.PacketConn` for the UDP mux, tested over [`mengelbart/netsim`](https://github.com/mengelbart/netsim)
   - tested interop with a full-ICE `pion/webrtc` client
4. **Application media:** application-sourced `PublishedTrack` with `WriteRTP` and keyframe-request callback, `OnRTP` tap before rewriting. Needed for mrtp's MoQ bridging milestone.
5. **Hardening:** ICE restart, connection state machine, stats, congestion-control tuning, CCFB (RFC 8888) negotiation once `cca` supports it, load and soak tests, API cleanup.

## Risks

| Risk | Why it bites | Mitigation |
| --- | --- | --- |
| Congestion control and layer switching | Wrong estimates cause freezes or wasted bandwidth | Use `cca` controllers behind a factory. Add a simple, conservative layer policy first |
| Own RTP pipeline | Pacing, feedback, NACK and stats are reimplemented instead of taken from `interceptor` | Keep each stage small and unit-tested, test under impairment with `netsim` early |
| Pion v5 release candidates | `ice/v5` and `stun/v5` APIs may still change before v5 | Wrap them behind internal interfaces, bump to the final release when it ships |
| Safari and Firefox SDP differences | Simulcast, codec profiles (H.264 especially) and extension support differ | Test all three browsers from phase 2. Keep a corpus of real offers and answers as test fixtures |
| Keyframe handling when switching layers | Switching without a keyframe shows corruption | Rewrite seq/timestamps per subscriber, request PLI, switch on keyframe boundaries |
| Renegotiation races | Overlapping offers, rollback, lost candidates | Server-only offers on the subscriber, serialized with a queue |
| ICE and NAT behavior | ICE-lite needs correct public candidates, UDP mux config and firewalls | Pin down the deployment model early: public IPs, port range, TURN fallback |
| Pion API changes | Library APIs shift between major versions | Pin versions, wrap each library behind a small internal interface |
| Scope creep toward full W3C parity | Each extra feature multiplies browser matrix testing | Hold the non-goals list |

## Testing

- Real browser offers and answers are recorded as fixtures under `testdata/` and replayed in unit tests of the SDP layer.
- Chrome, Firefox and Safari smoke tests (headless where possible) cover publish, subscribe and layer switching.
- A full-ICE `pion/webrtc` client runs the same publish and subscribe tests against the ICE-lite server in CI.
- Packet-loss and bandwidth-limit tests run in-process over `netsim` PacketConns (with ECN), plus network shaping for browser tests. They are added early, since most defects only show under impairment.

## References

Verify RFC numbers before relying on them.

| Topic | Document |
| --- | --- |
| JSEP (offer/answer rules for browsers) | RFC 8829 |
| ICE and ICE in SDP | RFC 8445, RFC 8839 |
| BUNDLE, rtcp-mux | RFC 8843, RFC 5761 |
| DTLS-SRTP | RFC 5764 |
| RTP header extensions | RFC 8285 |
| RID and simulcast in SDP | RFC 8851, RFC 8853 |
| RTCP feedback and retransmission | RFC 4585, RFC 4588 |
| SCTP data channels in SDP | RFC 8841 |
| Transport-wide congestion control | transport-cc IETF draft (also in Chrome's source) |
| RTP congestion control feedback (CCFB) | RFC 8888 |

Design references: Pion examples (simulcast, broadcast/SFU), `pion/webrtc`, LiveKit server. Related repos: `mengelbart/cca` (congestion controllers), `mengelbart/netsim` (network simulator), `mengelbart/mrtp` (first consumer).
