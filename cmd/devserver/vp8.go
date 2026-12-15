package main

import (
	"slices"

	"github.com/pion/rtp/codecs"
)

// vp8Rewriter keeps the optional VP8 payload counters continuous across simulcast layers.
// Each counter follows increments from the selected layer until the next keyframe switch.
type vp8Rewriter struct {
	pictureID vp8Counter
	tl0       vp8Counter
	keyIndex  vp8Counter
}

func (r *vp8Rewriter) switchLayer() {
	r.pictureID.switched = true
	r.tl0.switched = true
	r.keyIndex.switched = true
}

// rewrite updates a subscriber's copy of the payload before it is saved for RTX.
func (r *vp8Rewriter) rewrite(payload []byte) []byte {
	var vp8 codecs.VP8Packet
	if _, err := vp8.Unmarshal(payload); err != nil || vp8.X == 0 {
		return payload
	}
	offset := 2
	if vp8.I != 0 {
		const pictureMask = 0x7fff
		inputMask := uint16(pictureMask)
		if payload[offset]&0x80 == 0 {
			inputMask = 0x7f
			// Use a 15-bit output consistently, even if an input wraps at 7 bits.
			payload = slices.Insert(payload, offset+1, 0)
		}
		id := r.pictureID.rewrite(vp8.PictureID, inputMask, pictureMask)
		payload[offset], payload[offset+1] = 0x80|byte(id>>8), byte(id)
		offset += 2
	}
	if vp8.L != 0 {
		payload[offset] = byte(r.tl0.rewrite(uint16(vp8.TL0PICIDX), 0xff, 0xff))
		offset++
	}
	if vp8.K != 0 {
		id := r.keyIndex.rewrite(uint16(vp8.KEYIDX), 0x1f, 0x1f)
		payload[offset] = payload[offset]&0xe0 | byte(id)
	}
	return payload
}

type vp8Counter struct {
	lastInput, lastOutput uint16
	started, switched     bool
}

func (c *vp8Counter) rewrite(input, inputMask, outputMask uint16) uint16 {
	if !c.started {
		c.lastInput, c.lastOutput = input, input
		c.started, c.switched = true, false
		return input
	}
	if c.switched {
		c.lastInput, c.lastOutput = input, (c.lastOutput+1)&outputMask
		c.switched = false
		return c.lastOutput
	}
	delta := (input - c.lastInput) & inputMask
	if delta > inputMask/2 {
		// Subtract the input modulus before mapping a reordered packet.
		return (c.lastOutput + delta - (inputMask + 1)) & outputMask
	}
	c.lastInput = (c.lastInput + delta) & outputMask
	c.lastOutput = (c.lastOutput + delta) & outputMask
	return c.lastOutput
}
