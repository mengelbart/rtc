# rtc

WebRTC for Go servers, built on Pion's libraries. The server side is ICE-lite only: it answers connectivity checks but never runs its own, so it works only where clients such as browsers or `pion/webrtc` run full ICE and can reach a public address. That makes it less complete than `pion/webrtc` and useful only for servers.

It is a thin layer of independent packages: ICE-lite, DTLS and SRTP behind one connection, stateless offer/answer helpers, and separate RTP building blocks. There is no `PeerConnection` or session object. The application owns connection topology, renegotiation, routing and signaling, and uses only the parts it needs.

There are no data channels. `jsep` can parse and write data channel sections, but `transport` carries only RTP and RTCP, so applications reject them in answers.

## Packages

```
┌──────────────────────────────────────────────────────────┐
│ Application: topology, routing, renegotiation, signaling │
├────────────────┬───────────────────┬─────────────────────┤
│ jsep           │ media/...         │                     │
├────────────────┴───────────────────┘                     │
│ transport: ICE-lite + DTLS + SRTP on a shared UDP mux    │
├──────────────────────────────────────────────────────────┤
│ Pion: ice, dtls, srtp, sdp, rtp, rtcp, stun              │
└──────────────────────────────────────────────────────────┘
```

| Package | Contents |
| --- | --- |
| `transport` | `Mux` shares one UDP socket (or any `net.PacketConn`) between many `Conn`s. A `Conn` is one ICE-lite, DTLS and SRTP connection that reads and writes plaintext RTP and RTCP, with socket receive time and ECN codepoints. |
| `jsep` | Stateless SDP handling: `Parse`, `DefaultRules` to validate remote descriptions, `Offer`, `Answer` and `CheckAnswer` built from a `Local` description the application fills. |
| `media/pacer` | Send queue paced by a [`cca`](https://github.com/mengelbart/cca) congestion controller through `cca/rtpcc`. |
| `media/feedback` | Transport-cc or CCFB (RFC 8888) feedback from received packets. CCFB carries ECN. |
| `media/nack` | NACK generation, send history, retransmission and RTX. |
| `media/keyframe` | Keyframe detection, PLI and FIR parsing and rate-limited requests. |
| `media/streams` | Maps packets to the mid and RID of their stream. |
| `media/rewrite` | Maps packets of switching input streams onto one output SSRC with contiguous sequence numbers and timestamps. |

The layers do not import each other, except that `jsep` uses `transport.Parameters`, `transport.Fingerprint` and `transport.DTLSRole`, and `media/pacer` uses `transport.ECN` and `transport.ErrClosed`. `transport.Conn` is a concrete type. Code that needs a fake declares its own small interface over the methods it uses.

## Usage

A server connection goes through these steps:

1. Create one `transport.Mux` with `ListenMux` or `NewMux`, and one `transport.Conn` per connection with `transport.New`.
2. Fill a `jsep.Local` with `Conn.LocalParameters` and the media sections, then build an offer with `jsep.Offer` or an answer to a parsed remote description with `jsep.Answer`. Exchange SDP and candidates over your own signaling.
3. Call `Conn.Start` with the remote parameters (`Description.Transport`) and the local DTLS role. `jsep.CheckAnswer` returns the role for offers you sent. The server answers with `setup:passive`, so it is DTLS server for offers it receives.
4. Read packets with `Conn.OnRTP` and `Conn.OnRTCP`. Send with `Conn.WriteRTP`, or through a `media/pacer` that calls it.

`Example_sendTrack` in `transport` shows these steps for a server that sends one VP8 track to a client, paced with GCC and with keyframe requests passed to the application.

`jsep.DefaultRules` accepts one BUNDLE group with rtcp-mux, `UDP/TLS/RTP/SAVPF`, and simulcast via RID and `a=simulcast`. It rejects everything else with an error. Applications can replace the rules.

For congestion control, create a `cca` GCC controller per sending connection from `cca/registry` and hand its constructor to `media/pacer`. The pacer assigns transport-wide sequence numbers and reads the client's feedback. On receiving connections, `media/feedback` builds transport-cc or CCFB reports from the receive times and ECN codepoints `transport` reports. CCFB needs no header extension and is negotiated with `jsep.FeedbackCCFB` in `jsep.Media.Feedback`.

## Reference SFU

`cmd/devserver` is a reference SFU built only from the public packages. It is an example and a test target, not a production server. Each client has a publisher connection (client offers) and a subscriber connection (server offers). The SFU forwards VP8 and Opus, selects simulcast layers per subscriber from the pacer's rate and retransmits with NACK/RTX.

```sh
cd cmd/devserver
go run .
```

Open http://localhost:8080 in two tabs and publish in both. Every client's camera and microphone is forwarded to all other clients. The server uses one UDP port, 50000. Browsers allow `getUserMedia` only on `localhost` or over HTTPS.

| Flag | Effect |
| --- | --- |
| `-http` | HTTP listen address, default `localhost:8080` |
| `-udp` | UDP listen address of the mux, default `:50000` |
| `-cc` | Congestion controller of the subscriber connections: `gcc` (default) or `none` |
| `-handler log` | Only log signaling messages |
| `-nat1to1` | Advertised IPs behind a 1:1 NAT |
| `-loopback` | Advertise loopback host candidates |
| `-debug` | Log at debug level, including offers and answers |

`cmd/devserver` is its own module, so test-only dependencies such as `pion/webrtc` stay out of the library. `cmd/sdpdump` prints the parsed `jsep.Description` of SDP files and their rule violations.

## Development

Go 1.27 or newer. The library uses `pion/dtls/v4`, `pion/ice/v5` and `pion/stun/v5`. `ice/v5` and `stun/v5` are release candidates. `pion/webrtc` is only a dependency of `cmd/devserver`, for the full-ICE test client in `cmd/devserver/internal/pionclient`. ECN on real UDP sockets works on Linux only, other platforms send and report `ECNNotECT`.

Run `go test ./...` in the root and in `cmd/devserver`, since the root module does not include it. Tests cover recorded Chrome and Firefox SDP under `testdata/`, unit tests per `media` package, the reference SFU against the `pion/webrtc` test client, and loss, rate-limit and ECN tests over [`mengelbart/netsim`](https://github.com/mengelbart/netsim).

`go test -run TestBrowserBandwidthLimit -v -browsers chrome,firefox .` in `cmd/devserver` checks layer switching behind a bandwidth limit in headless Chrome and Firefox. It needs both browsers installed and is skipped without `-browsers`.

`TestBrowserWAN` takes the same flag and measures GCC over emulated WAN paths (30 to 150 ms RTT, 600 kbit/s to 2 Mbit/s, short to long queues). It checks that the subscriber gets a suitable layer for at least 90% of the time, and logs the used capacity and the queueing delay. Select a single path with `-run TestBrowserWAN/chrome/dsl`. Don't run browser tests in parallel, CPU load changes the results.

## References

| Topic | Document |
| --- | --- |
| JSEP | RFC 8829 |
| ICE and ICE in SDP | RFC 8445, RFC 8839 |
| BUNDLE, rtcp-mux | RFC 8843, RFC 5761 |
| DTLS-SRTP | RFC 5764 |
| RTP header extensions | RFC 8285 |
| RID and simulcast in SDP | RFC 8851, RFC 8853 |
| RTCP feedback and retransmission | RFC 4585, RFC 4588 |
| Transport-wide congestion control | draft-holmer-rmcat-transport-wide-cc-extensions |
| RTP congestion control feedback (CCFB) | RFC 8888 |
| ECN for RTP over UDP | RFC 6679 |

## License

MIT, see [LICENSE](LICENSE).
