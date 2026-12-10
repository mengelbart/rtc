# webrtc-go

A browser-facing SFU built on Pion's transport libraries, with its own publisher/subscriber API instead of the W3C `PeerConnection` shape. The transport stays Pion's. Only the orchestration layer is ours.

Work is tracked in GitHub issues. Each issue states its dependencies and acceptance criteria.

## Goals

- Browsers (Chrome, Safari, Firefox) publish and subscribe over WebRTC.
- A small Go API built around tracks, publishers and subscribers, with no transceivers or generic offer/answer.
- Simulcast (and later SVC) with server-side layer selection.
- Congestion control and RTCP feedback good enough for production.

## Non-goals (v1)

- Generic peer-to-peer WebRTC or a full W3C-compatible API.
- Server-initiated renegotiation on the publisher connection.
- Non-bundled SDP, legacy `a=ssrc`-only browsers, plan-b.
- Rewriting ICE, DTLS, SRTP or SCTP.

Review this list at each phase gate to avoid scope creep.

## Design decisions

| Decision | Choice | Alternative considered |
| --- | --- | --- |
| Transport libraries | Compose `pion/ice`, `dtls`, `srtp`, `sctp`, `sdp`, `interceptor` directly | Keep `pion/webrtc` internally behind our API |
| Connections per client | Two: publisher (client offers), subscriber (server offers) | One connection with renegotiation |
| ICE role | Server is ICE-lite, DTLS server (passive) | Full ICE agent on the server |
| Signaling | Our own protocol (WebSocket or similar), WHIP/WHEP optional later | WHIP/WHEP only |
| Codecs v1 | VP8, H.264, Opus | Add VP9/AV1 SVC later |

Open questions: target scale (rooms and subscribers per node), deployment network (public IPs, TURN), and whether H.264 is required for Safari reach.

## Architecture

```
┌──────────────────────────────────────────────┐
│ Application (rooms, auth, signaling server)  │
├──────────────────────────────────────────────┤
│ Session layer (this repo)                    │
│  publisher/subscriber API, SDP negotiation,  │
│  ICE→DTLS→SRTP/SCTP wiring, RTP forwarding   │
├──────────────────────────────────────────────┤
│ Pion: ice, dtls, srtp, sctp, sdp, rtp, rtcp, │
│       interceptor, stun                      │
└──────────────────────────────────────────────┘
```

The session layer is the only new code. It owns negotiation and RTP forwarding and delegates every wire protocol to Pion. Each Pion library is wrapped behind a small internal interface and its version is pinned.

## Restricted negotiation for browsers

Browsers always speak JSEP and SDP, so the server parses and generates it, but accepts only a narrow subset and rejects the rest with a clear error.

**Rules the server enforces**

- One BUNDLE group, rtcp-mux required, `a=setup:passive` on the server side.
- Server is ICE-lite and sends host and optional TURN/NAT-mapped candidates. Browsers do the connectivity checks.
- Fixed codec list and payload types chosen by us, with RTX/NACK, transport-wide CC and a small set of header extensions (mid, rid, repaired-rid, abs-send-time or transport-cc).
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

// Engine owns shared resources: UDP mux, port range, codec config, interceptors.
type Engine struct{ /* ... */ }

func New(cfg Config) (*Engine, error)

type Config struct {
    ICE          ICEConfig       // ice-lite, UDP mux port, public IPs, TURN
    Codecs       []Codec         // fixed list and payload types
    Interceptors InterceptorSet  // NACK, TWCC, GCC, stats
    Logger       Logger
}

// Session = one browser client. Holds a publisher and a subscriber transport.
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
func (t *PublishedTrack) OnRTP(func(Layer, *rtp.Packet))  // tap for recording

type Subscription struct{ /* ... */ }
func (s *Subscription) SetLayer(l LayerSelector)  // pin, auto, or pause
func (s *Subscription) Stats() SubStats
```

- Signaling-agnostic: methods take and return SDP strings and candidates, so WebSocket, HTTP (WHIP/WHEP-style) or gRPC all work.
- Forwarding is internal. `OnRTP` is an optional tap for recording and analysis.
- Layer selection is a replaceable policy object, driven by bandwidth estimates and subscriber requests.
- Unit-testable without a network by running two `Session`s against a fake transport.

## Roadmap

A phase ends only when its gate passes in real browsers (Chrome, Firefox, Safari).

1. **Spike:** UDP mux plus ICE-lite, DTLS passive, SRTP keyed from the DTLS handshake, one RTP track echoed back.
2. **Negotiation:** SDP subset parser and generator, publisher answer, server-offered subscriber connection, trickle candidates.
3. **Forwarding:** per-subscriber SSRC, sequence and timestamp rewriting, RID-based simulcast, keyframe requests, interceptor chain.
4. **Hardening:** ICE restart, connection state machine, stats, congestion-control tuning, load and soak tests, API cleanup.

## Risks

| Risk | Why it bites | Mitigation |
| --- | --- | --- |
| Congestion control and layer switching | Wrong estimates cause freezes or wasted bandwidth | Start from `interceptor`'s TWCC/GCC pieces. Add a simple, conservative layer policy first |
| Safari and Firefox SDP differences | Simulcast, codec profiles (H.264 especially) and extension support differ | Test all three browsers from phase 2. Keep a corpus of real offers and answers as test fixtures |
| Keyframe handling when switching layers | Switching without a keyframe shows corruption | Rewrite seq/timestamps per subscriber, request PLI, switch on keyframe boundaries |
| Renegotiation races | Overlapping offers, rollback, lost candidates | Server-only offers on the subscriber, serialized with a queue |
| ICE and NAT behavior | ICE-lite needs correct public candidates, UDP mux config and firewalls | Pin down the deployment model early: public IPs, port range, TURN fallback |
| Pion API changes | Library APIs shift between major versions | Pin versions, wrap each library behind a small internal interface |
| Scope creep toward full W3C parity | Each extra feature multiplies browser matrix testing | Hold the non-goals list |

## Testing

- Real browser offers and answers are recorded as fixtures under `testdata/` and replayed in unit tests of the SDP layer.
- Chrome, Firefox and Safari smoke tests (headless where possible) cover publish, subscribe and layer switching.
- Packet-loss and bandwidth-limit tests (network shaping) are added early, since most defects only show under impairment.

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

Design references: Pion examples (simulcast, broadcast/SFU), `pion/webrtc`, LiveKit server.
