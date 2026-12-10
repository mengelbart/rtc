# SDP fixtures

Publisher offers replayed by the tests in `jsep` and `cmd/devserver`. Every `*.sdp` file in this
directory must parse and validate. Every file in `invalid/` must fail validation with the errors
listed for it in `invalidFixtures` in `jsep/parse_test.go`. Every valid file must also be answered.

**These offers are reconstructed, not captured.** They were written by hand to match the shape of
real offers from the named browser versions (attribute order, codec lists, payload types, extmap
ids, rid and simulcast lines, ssrc groups), with made-up credentials, fingerprints and SSRCs.
Replace them with real captures from the devserver download link (#3) and keep the file names.

Files are stored with CRLF line endings, as browsers produce them.

| File | Contents |
| --- | --- |
| `chrome-131-audio-video.sdp` | `addTrack` audio and video, sendrecv, FID ssrc-group, host candidates |
| `chrome-131-audio-video-datachannel.sdp` | As above plus an SCTP data channel section |
| `chrome-131-simulcast.sdp` | Audio plus sendonly video with rids `q`, `h`, `f` and `a=simulcast`, no ssrc lines |
| `firefox-133-audio-video.sdp` | `addTrack` audio and video, session-level fingerprint, extmap directions |
| `firefox-133-simulcast.sdp` | Sendonly audio and video with rids `q`, `h`, `f` and `a=simulcast` |
| `safari-18-audio-video.sdp` | `addTrack` audio and video, H.264 first, H.265 offered |
| `invalid/no-bundle.sdp` | No `a=group:BUNDLE` |
| `invalid/bundle-incomplete.sdp` | Video section outside the BUNDLE group |
| `invalid/no-rtcp-mux.sdp` | No `a=rtcp-mux` |
| `invalid/no-fingerprint.sdp` | No DTLS fingerprint |
| `invalid/passive-setup.sdp` | `a=setup:passive` on the client side |
| `invalid/rtp-avp.sdp` | Plain `RTP/AVP` instead of DTLS-SRTP |
| `invalid/plan-b.sdp` | Plan B: two tracks per m-section, signaled by ssrc only |
| `invalid/ssrc-simulcast.sdp` | Legacy SSRC simulcast with `a=ssrc-group:SIM` |

Print the parsed model of a file:

```
go run ./cmd/sdpdump testdata/sdp/chrome-131-simulcast.sdp
```
