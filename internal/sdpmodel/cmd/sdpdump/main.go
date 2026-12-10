// Command sdpdump prints the parsed model of SDP files as JSON and reports validation errors.
//
//	go run ./internal/sdpmodel/cmd/sdpdump testdata/sdp/chrome-131-simulcast.sdp
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/mengelbart/webrtc-go/internal/sdpmodel"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: sdpdump <file.sdp>...")
		os.Exit(2)
	}
	failed := false
	for _, path := range os.Args[1:] {
		if err := dump(path); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

func dump(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d, err := sdpmodel.Parse(raw)
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	if err := d.Validate(); err != nil {
		return fmt.Errorf("invalid:\n%w", err)
	}
	return nil
}
