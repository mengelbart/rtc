package simulcast

import "strings"

// Codec is a video codec whose keyframes IsKeyframe can detect.
type Codec int

// Supported codecs.
const (
	VP8 Codec = iota + 1
	VP9
	H264
	AV1
)

// CodecFromMimeType maps a MIME type such as "video/VP8" to a Codec, ignoring case.
func CodecFromMimeType(mime string) (Codec, bool) {
	switch strings.ToLower(mime) {
	case "video/vp8":
		return VP8, true
	case "video/vp9":
		return VP9, true
	case "video/h264":
		return H264, true
	case "video/av1":
		return AV1, true
	}
	return 0, false
}

// IsKeyframe reports whether an RTP payload starts a keyframe of codec.
//
// Only the packet that carries the start of the frame is detected, later packets of the same
// keyframe return false. For H.264 a keyframe start is an IDR slice or an SPS, so that parameter
// sets sent before the IDR belong to the switch. For AV1 it is the N bit of the aggregation
// header (new coded video sequence).
func IsKeyframe(codec Codec, payload []byte) bool {
	switch codec {
	case VP8:
		return isVP8Keyframe(payload)
	case VP9:
		return isVP9Keyframe(payload)
	case H264:
		return isH264Keyframe(payload)
	case AV1:
		return len(payload) > 0 && payload[0]&0x08 != 0
	}
	return false
}

func isVP8Keyframe(p []byte) bool {
	if len(p) < 1 {
		return false
	}
	x, s, pid := p[0]&0x80 != 0, p[0]&0x10 != 0, p[0]&0x07
	if !s || pid != 0 {
		return false
	}
	i := 1
	if x {
		if len(p) < 2 {
			return false
		}
		ext := p[1]
		i = 2
		if ext&0x80 != 0 { // PictureID
			if len(p) <= i {
				return false
			}
			if p[i]&0x80 != 0 {
				i++
			}
			i++
		}
		if ext&0x40 != 0 { // TL0PICIDX
			i++
		}
		if ext&0x30 != 0 { // TID or KEYIDX
			i++
		}
	}
	if len(p) <= i {
		return false
	}
	return p[i]&0x01 == 0
}

func isVP9Keyframe(p []byte) bool {
	if len(p) < 1 {
		return false
	}
	hasPID, hasLayers, inter, begin := p[0]&0x80 != 0, p[0]&0x20 != 0, p[0]&0x40 != 0, p[0]&0x08 != 0
	if inter || !begin {
		return false
	}
	if !hasLayers {
		return true
	}
	off := 1
	if hasPID {
		if len(p) <= off {
			return false
		}
		if p[off]&0x80 != 0 {
			off++
		}
		off++
	}
	if len(p) <= off {
		return false
	}
	return (p[off]>>1)&0x07 == 0
}

func isH264Keyframe(p []byte) bool {
	if len(p) < 1 {
		return false
	}
	switch t := p[0] & 0x1f; {
	case t == 5 || t == 7:
		return true
	case t == 24: // STAP-A
		for i := 1; i+2 < len(p); {
			size := int(p[i])<<8 | int(p[i+1])
			i += 2
			if size == 0 || i+size > len(p) {
				return false
			}
			if n := p[i] & 0x1f; n == 5 || n == 7 {
				return true
			}
			i += size
		}
	case t == 28: // FU-A
		return len(p) >= 2 && p[1]&0x80 != 0 && p[1]&0x1f == 5
	}
	return false
}
