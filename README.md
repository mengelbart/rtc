# webrtc-go

A thin Go layer that bundles WebRTC session setup on top of Pion's transport libraries: ICE-lite, DTLS and SRTP behind one transport, offer/answer helpers for browsers, and independent RTP building blocks. It has no `PeerConnection`, no session object and no built-in SFU. Applications compose the pieces themselves and decide how media is routed.

Work is tracked in GitHub issues. Each issue states its dependencies and acceptance criteria.

## Goals

- Browsers (Chrome, Firefox) and full-ICE `pion/webrtc` clients connect to a Go server.
- The application owns connection topology, renegotiation timing, routing and signaling. The library never decides them.
- Every layer is usable on its own: a transport without the SDP helpers, the SDP helpers without the RTP parts, any RTP part without the others.
- Raw packet access with the metadata congestion control research needs: receive time and ECN in, ECN marking out.
- Congestion control from [`mengelbart/cca`](https://github.com/mengelbart/cca), driven by our own pacer without Pion's `interceptor`.
- A reference SFU, built only from the public packages, for browser gate tests and as a worked example.

## Non-goals (v1)

- A `PeerConnection`, session or engine object that owns transports, tracks and negotiation state.
- Rooms, subscriptions, forwarding policy or layer selection in a library package.
- Generic peer-to-peer WebRTC or a W3C-compatible API.
- Full ICE on the server. Transports are ICE-lite.
- Non-bundled SDP, legacy `a=ssrc`-only browsers, plan-b.
- Rewriting ICE, DTLS, SRTP or SCTP.
- Speaking non-WebRTC protocols (MoQ etc.).

Review this list at each phase gate to avoid scope creep.

## Why not pion/webrtc's ORTC API

`pion/webrtc` already offers objects below `PeerConnection` (`ICEGatherer`, `ICETransport`, `DTLSTransport`, `RTPSender`, `RTPReceiver`) and `SettingEngine.SetLite`. This repo differs in four ways: many transports share one caller-supplied UDP socket, DTLS is `dtls/v4` (1.3 with 1.2 fallback), there are no interceptors, and packets come with receive time and ECN.

## Design decisions

| Decision | Choice | Alternative considered |
| --- | --- | --- |
| Public API shape | Three layers of independent packages (`transport`, `jsep`, `media/...`), no session object | `Engine`/`Session`/`Subscription` API around an internal SFU |
| Transport libraries | Compose `pion/ice`, `dtls`, `srtp`, `sctp`, `sdp`, `rtp`, `rtcp` directly | Keep `pion/webrtc` internally |
| DTLS | `pion/dtls/v4`: DTLS 1.3, falling back to 1.2 | `dtls/v3` (DTLS 1.2 only) |
| RTP processing | Separate packages per stage (pacer, feedback, NACK, keyframe requests, simulcast layer identification), each a plain type the application wires. Forwarding logic (rewriting, layer selection) stays in the application | Pion `interceptor` chains, or one built-in pipeline |
| Connection topology | Application's choice. The reference SFU uses two per client: publisher (client offers), subscriber (server offers) | Fixed publisher/subscriber pair in the library |
| ICE role | Transports are ICE-lite. DTLS server when the client offers or answers `active`, DTLS client when it answers `passive`. Clients are full ICE | Full ICE agent on the server |
| Negotiation rules | Strict default rule set in `jsep`, replaceable by the application | Fixed rules inside the library |
| Signaling | Out of scope. `jsep` works on SDP strings, the application moves them | Built-in signaling protocol |
| Codecs | Chosen by the application. `jsep` ships a default list: VP8, H.264, Opus | Fixed list |
| Congestion control | `cca.Controller` per transport, driven by `media/pacer` through `cca/rtpcc`, created by the application | `cca/pion` interceptor, Pion's GCC/TWCC interceptors |
| CC feedback | transport-cc first, CCFB (RFC 8888, carries ECN) added next to it later | transport-cc only |
| Sockets | `transport.Mux` runs on a caller-supplied `net.PacketConn`, or opens its own | Library always opens its own sockets |

The reference SFU is an example of how to build an SFU on these packages, not a production server:

- **Scale:** there is no target number of rooms or subscribers.
- **Network:** it assumes a public IP or 1:1 NAT and a single UDP mux port. TURN is left to phase 5.
- **Codecs:** it forwards VP8 and Opus. H.264 forwarding is not part of v1.
- **Renegotiation:** it renegotiates immediately with one offer in flight. Changes that arrive meanwhile go into the next offer.

## Architecture

```
┌──────────────────────────────────────────────────────────┐
│ Application: topology, routing, renegotiation, signaling │
│  e.g. mrtp (MoQ relay), cmd/devserver (reference SFU)    │
├────────────────┬───────────────────┬─────────────────────┤
│ jsep           │ media/...         │                     │
│ parse, check,  │ pacer, feedback,  │                     │
│ build SDP      │ nack, keyframe,   │                     │
│                │ simulcast, ...    │                     │
├────────────────┴───────────────────┤                     │
│ transport: ICE-lite + DTLS + SRTP on a shared UDP mux,   │
│ plaintext RTP/RTCP with receive metadata                 │
├──────────────────────────────────────────────────────────┤
│ Pion: ice, dtls, srtp, sctp, sdp, rtp, rtcp, stun        │
└──────────────────────────────────────────────────────────┘
```

The three layers do not import each other, except that `jsep` reads and writes `transport.Parameters` and `media/pacer` uses `transport.ECN` and `transport.ErrClosed`. Each Pion library is wrapped behind a small internal interface and its version is pinned.

- **`transport`** bundles the session setup: one ICE-lite, DTLS and SRTP connection per `Conn`, many of them on one `Mux`. `Conn` is a concrete type, consumers that need a fake declare their own small interface. It exposes the local and remote ICE/DTLS parameters for SDP, trickled candidates, state, and plaintext RTP and RTCP. It knows nothing about tracks, m-sections or codecs.
- **`jsep`** is stateless. It parses and validates a remote description against a rule set, and builds an offer or answer from a plain struct the application fills: mids, directions, codecs, extensions, SSRCs, RIDs, simulcast and msid. It keeps no signaling state and no offer queue.
- **`media/...`** are independent packet-level parts. Each takes packets and time as input and returns packets or decisions. None of them owns a goroutine, a transport or a socket unless its doc says so.

The application decides how many transports a client has, who offers, when to renegotiate, which packets go where and how they are rewritten.

### Applications

[mrtp](https://github.com/mengelbart/mrtp) v2, a MoQ and WebRTC relay, is the first consumer. It builds its WebRTC side from `transport`, `jsep` and the `media` parts it needs. Media from MoQ is written straight to a transport with `WriteRTP`, and media from browsers is read straight from `OnRTP`. No extra hooks are needed for bridging. If mrtp needs something only a library session object could provide, a lower layer is missing a hook.

`cmd/devserver` contains the reference SFU: a publisher and a subscriber transport per client, server-offered renegotiation through a queue, per-subscriber rewriting and simulcast layer selection driven by the pacer's rate. Rewriting and layer selection live in `cmd/devserver/internal` because only a forwarding server needs them. It is the gate test for browsers and the worked example of how the layers compose. It is not a library package.

### Congestion control

The application creates one `cca.Controller` per sending transport, from `cca/registry` by name (Copa and GCC today, NADA and SCReAM later), and hands it to a `media/pacer`. The pacer queues outgoing RTP and releases packets when `cca/rtpcc` allows it. `rtpcc` assigns transport-wide sequence numbers in send order, tracks packets in flight and RTT, and feeds feedback reports into the controller. `cca/pion/rtcpfb` converts between RTCP and `rtpcc`.

On receiving transports, `media/feedback` generates transport-cc feedback with `pion/rtcp` from the receive time `transport` reports, for the client's own bandwidth estimation. CCFB uses the same input plus ECN.

webrtc-go uses the `cca` core module (standard library only) and `cca/pion/rtcpfb` (`pion/rtcp` and `pion/rtp` only), never `cca/pion` or `pion/interceptor`.

### Repository layout

| Path | Contents |
| --- | --- |
| `transport/` | `Mux`, `Conn` |
| `jsep/` | SDP parsing, validation rules, offer and answer generation |
| `media/` | One package per RTP stage: `pacer`, `feedback`, `nack`, `simulcast`, `keyframe` |
| `internal/` | Wrappers around each Pion library and other internals |
| `cmd/devserver/` | Reference SFU, dev signaling server and browser test page |
| `cmd/sdpdump/` | Prints the parsed `jsep.Description` of SDP files and rule violations |
| `testdata/` | Recorded browser SDP offers and answers |

`cmd/devserver` is its own module, so that test-only dependencies such as `pion/webrtc` stay out of the library. Run `go run .` in `cmd/devserver` and open http://localhost:8080 to publish camera and microphone from a browser. The default `sfu` handler forwards every client's camera and microphone to all other clients, so open the page in two tabs and publish in both. It uses one UDP mux on port 50000. `-cc` selects the congestion controller of the subscriber transports (`copa`, `gcc` or `none`). `-handler log` only logs signaling messages. `-nat1to1` sets the advertised IPs, `-debug` logs offers and answers. Browsers allow `getUserMedia` on `localhost` or over HTTPS only.

Pion versions follow the `pion/webrtc/v5` line (`dtls/v4`, `ice/v5`, `stun/v5`), for DTLS 1.3. `ice/v5` and `stun/v5` are release candidates until v5 is released. Run `go mod download` once in the root and in `cmd/devserver` to build offline.

## API sketch

A starting point, not a spec.

```go
package transport

// Mux multiplexes all transports over one UDP socket.
func NewMux(conn net.PacketConn, cfg MuxConfig) (*Mux, error) // conn is caller-owned
func ListenMux(addr string, cfg MuxConfig) (*Mux, error)

type Config struct {
    Mux             *Mux
    Certificate     *Certificate // nil generates one, shareable across transports
    PublicAddrs     []netip.Addr // announced for 1:1 NAT
    IncludeLoopback bool
    Logger          *slog.Logger
}

// Packet is a received, decrypted RTP or RTCP packet.
type Packet struct {
    Data     []byte    // valid until the callback returns
    Received time.Time // socket receive time
    ECN      ECN
}

// Conn is one bundled ICE, DTLS and SRTP connection.
type Conn struct{ /* unexported */ }

func New(cfg Config) (*Conn, error)

func (c *Conn) LocalParameters() Parameters // ufrag, pwd, fingerprints, candidates
func (c *Conn) Start(remote Parameters, role DTLSRole) error
func (c *Conn) AddRemoteCandidate(cand string) error
func (c *Conn) OnLocalCandidate(func(cand string))
func (c *Conn) OnStateChange(func(State))
func (c *Conn) OnRTP(func(Packet))
func (c *Conn) OnRTCP(func(Packet))
func (c *Conn) WriteRTP(pkt []byte, ecn ECN) (sent time.Time, err error)
func (c *Conn) WriteRTCP(pkt []byte) error
func (c *Conn) Close() error
```

```go
package jsep

// Rules decides which remote descriptions are accepted. DefaultRules is strict.
type Rules interface{ Check(*Description) error }

func Parse(sdp string) (*Description, error)
func (d *Description) Transport() transport.Parameters

// Local is what the application wants to send and receive, one entry per m-section.
type Local struct {
    Transport transport.Parameters
    Media     []Media // mid, kind, direction, codecs, extensions, SSRCs, RIDs, msid
}

func Offer(l Local) (string, error)
func Answer(remote *Description, l Local) (string, error) // checks l against the offer
func CheckAnswer(offer Local, answer *Description) (transport.DTLSRole, error) // checks a remote answer against our offer

// Helpers for filling Local from an offer.
func DefaultCodecs(Kind) []Codec
func DefaultHeaderExtensions(Kind) []HeaderExtension
func MatchCodecs(offered, supported []Codec) []Codec
func MatchHeaderExtensions(offered, supported []HeaderExtension) []HeaderExtension
```

```go
package pacer   // media/pacer

type WriteFunc func(pkt []byte, ecn transport.ECN) (sent time.Time, err error) // (*transport.Conn).WriteRTP

// New returns a send queue. A nil ctrl sends unpaced.
func New(ctrl rtpcc.NewControllerFunc, write WriteFunc, opts Options) *Pacer
func (p *Pacer) Run(ctx context.Context) error // send loop, run by the application
func (p *Pacer) Enqueue(pkt *rtp.Packet) error
func (p *Pacer) HandleRTCP(pkts []rtcp.Packet, now time.Time) error
func (p *Pacer) Rate() uint64 // bit/s, input for layer selection
```

The other `media` packages follow the same pattern: `simulcast` maps packets to RIDs and detects keyframes, `nack` keeps a send history and answers NACKs, `keyframe` rate-limits PLI and FIR, `feedback` builds transport-cc and CCFB reports.

## Restricted negotiation for browsers

Browsers always speak JSEP and SDP. `jsep.DefaultRules` accepts only a narrow subset and rejects the rest with a clear error. Applications can relax or replace them.

**Default rules**

- One BUNDLE group, rtcp-mux required. The server answers `a=setup:passive` and offers `a=setup:actpass`. `jsep.CheckAnswer` accepts `active` or `passive` in the answer and returns the server's DTLS role for `Start`.
- The server is ICE-lite and sends host or NAT-mapped candidates. Clients do the connectivity checks.
- Codec list and payload types from the `Local` description, with RTX/NACK, transport-wide CC and a small set of header extensions (mid, rid, repaired-rid, abs-send-time or transport-cc).
- Feedback mechanisms are a list, not a single choice, so `a=rtcp-fb` for CCFB (RFC 8888) can be offered next to `transport-cc` later.
- Simulcast via RID and `a=simulcast`. No plan-b, no legacy SSRC-only simulcast.

**Reference SFU topology**

The reference SFU in `cmd/devserver` uses two transports per client:

1. **Publisher:** the client creates the offer, the server answers. The server never renegotiates it. New tracks mean a new client offer.
2. **Subscriber:** the server creates the offer when tracks are added or removed, the client answers. Only the server offers, so there is no glare. Offers are serialized through a queue with one in flight at a time.

Other applications may use one sendrecv transport, client-offered receive transports (WHEP) or anything else the rules allow.

**Reference signaling messages**

| Message | Direction | Payload |
| --- | --- | --- |
| `join` | client → server | room, token, client capabilities |
| `publish-offer` / `publish-answer` | client ↔ server | SDP |
| `subscribe-offer` / `subscribe-answer` | server ↔ client | SDP |
| `candidate` | both | ICE candidate (trickle) |
| `track-published` / `track-removed` | server → client | track id, kind, simulcast layers |
| `subscribe` / `unsubscribe` | client → server | track ids, preferred layer |
| `ice-restart` | both | new ICE credentials via fresh offer |

## Roadmap

A phase ends only when its gate passes in real browsers (Chrome, Firefox). Safari is untested, since testing it needs a Mac. From phase 3 on, the gate also requires a full-ICE `pion/webrtc` client.

1. **Spike:** UDP mux plus ICE-lite, DTLS passive, SRTP keyed from the DTLS handshake, one RTP track echoed back.
2. **Public transport and negotiation:** `transport` with `Mux`, receive time and ECN. `jsep` parser, rules, offer and answer generation, trickle candidates. Gate: the devserver echoes a browser track over a server-offered second transport, using only public packages.
3. **Media parts and reference SFU:** `simulcast`, `keyframe`, `nack`, `pacer` with `cca`, `feedback` for transport-cc. The reference SFU in `cmd/devserver` composes them, with its own rewriting and layer selection. Also:
   - caller-supplied `net.PacketConn` for the mux, tested over [`mengelbart/netsim`](https://github.com/mengelbart/netsim)
   - tested interop with a full-ICE `pion/webrtc` client
4. **mrtp integration:** mrtp builds its WebRTC side and MoQ bridging from the public packages. Every missing hook is added to a lower layer, not worked around with a session object.
5. **Hardening:** ICE restart, transport state machine, stats, congestion-control tuning, CCFB (RFC 8888) once `cca` supports it, API cleanup.

## Risks

| Risk | Why it bites | Mitigation |
| --- | --- | --- |
| Composition burden | Every application writes the glue an SFU library would hide | Keep the reference SFU short and readable, document the wiring in package examples |
| Drift back to a session object | Convenience helpers grow into an `Engine` or `PeerConnection` | Hold the non-goals, mrtp must not need anything from `cmd/devserver` |
| Congestion control and layer switching | Wrong estimates cause freezes or wasted bandwidth | Use `cca` controllers. Start with a simple, conservative layer policy in the reference SFU |
| Own RTP parts | Pacing, feedback, NACK and stats are reimplemented instead of taken from `interceptor` | Keep each package small and unit-tested, test under impairment with `netsim` early |
| Pion v5 release candidates | `ice/v5` and `stun/v5` APIs may still change before v5 | Wrap them behind internal interfaces, bump to the final release when it ships |
| Browser SDP differences | Simulcast, codec profiles (H.264 especially) and extension support differ | Test Chrome and Firefox from phase 2. Keep a corpus of real offers and answers as test fixtures |
| Keyframe handling when switching layers | Switching without a keyframe shows corruption | The reference SFU switches layers on keyframes found with `simulcast.IsKeyframe`, `keyframe` requests PLI |
| Renegotiation races | Overlapping offers, rollback, lost candidates | Application concern. The reference SFU offers only from the server, serialized with a queue |
| ICE and NAT behavior | ICE-lite needs correct public candidates, UDP mux config and firewalls | Assume public IPs or 1:1 NAT and a single mux port, add TURN in phase 5 |
| Pion API changes | Library APIs shift between major versions | Pin versions, wrap each library behind a small internal interface |

## Testing

- Real browser offers and answers are recorded as fixtures under `testdata/` and replayed in `jsep` unit tests.
- Each `media` package is unit-tested with synthetic packets and a fake clock.
- Chrome and Firefox smoke tests (headless where possible) run against the reference SFU: publish, subscribe and layer switching.
- A full-ICE `pion/webrtc` client runs the same tests against the ICE-lite server in CI.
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
| ECN for RTP over UDP | RFC 6679 |

Design references: Pion examples (simulcast, broadcast/SFU), `pion/webrtc` (including its ORTC API), LiveKit server. Related repos: `mengelbart/cca` (congestion controllers), `mengelbart/netsim` (network simulator), `mengelbart/mrtp` (first consumer).
