package main

import (
	"bytes"
	"testing"
)

func TestVP8RewriteAcrossLayers(t *testing.T) {
	var r vp8Rewriter
	for _, tt := range []struct {
		name        string
		switchLayer bool
		input, want []byte
	}{
		{
			name:  "first frame",
			input: []byte{0x90, 0xf0, 0xff, 0xff, 255, 0x3f, 0x00},
			want:  []byte{0x90, 0xf0, 0xff, 0xff, 255, 0x3f, 0x00},
		},
		{
			name:        "new layer and counter wrap",
			switchLayer: true,
			input:       []byte{0x90, 0xf0, 126, 40, 0x26, 0x00},
			want:        []byte{0x90, 0xf0, 0x80, 0, 0, 0x20, 0x00},
		},
		{
			name:  "next frame",
			input: []byte{0x90, 0xf0, 127, 40, 0x66, 0x01},
			want:  []byte{0x90, 0xf0, 0x80, 1, 0, 0x60, 0x01},
		},
		{
			name:  "short input picture ID wraps",
			input: []byte{0x90, 0xf0, 0, 41, 0x06, 0x01},
			want:  []byte{0x90, 0xf0, 0x80, 2, 1, 0x00, 0x01},
		},
		{
			name:  "reordered packet keeps its original mapping",
			input: []byte{0x80, 0xf0, 127, 40, 0x66, 0x69},
			want:  []byte{0x80, 0xf0, 0x80, 1, 0, 0x60, 0x69},
		},
		{
			name:  "following packet extends the input picture ID to 15 bits",
			input: []byte{0x90, 0xf0, 0x80, 129, 42, 0x07, 0x00},
			want:  []byte{0x90, 0xf0, 0x80, 3, 2, 0x01, 0x00},
		},
		{
			name:  "no optional fields",
			input: []byte{0x10, 0x00},
			want:  []byte{0x10, 0x00},
		},
		{
			name:  "truncated descriptor",
			input: []byte{0x90, 0xf0, 0x80},
			want:  []byte{0x90, 0xf0, 0x80},
		},
	} {
		if tt.switchLayer {
			r.switchLayer()
		}
		if got := r.rewrite(tt.input); !bytes.Equal(got, tt.want) {
			t.Errorf("%s: got %x, want %x", tt.name, got, tt.want)
		}
	}
}
