// Command devserver is the development signaling server and browser test page.
package main

import (
	"embed"
	"flag"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/registry"
	"github.com/mengelbart/cca/rtpcc"
	"github.com/mengelbart/webrtc-go/transport"
)

//go:embed static
var staticFiles embed.FS

func main() {
	httpAddr := flag.String("http", "localhost:8080", "HTTP listen address")
	udpAddr := flag.String("udp", ":50000", "UDP listen address of the ICE mux")
	nat1to1 := flag.String("nat1to1", "", "comma-separated IPs advertised instead of the host candidate addresses")
	loopback := flag.Bool("loopback", false, "advertise loopback host candidates")
	handler := flag.String("handler", "sfu", "message handler: sfu or log")
	cc := flag.String("cc", "copa", "congestion controller of subscribers: "+strings.Join(registry.Names(), ", ")+" or none")
	debug := flag.Bool("debug", false, "log at debug level, including SDP")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	fail := func(msg string, err error) {
		log.Error(msg, "err", err)
		os.Exit(1)
	}

	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		fail("static files", err)
	}

	var h Handler
	switch *handler {
	case "log":
		h = &logHandler{log: log}
	case "sfu":
		var ctrl rtpcc.NewControllerFunc
		if *cc != "none" {
			if !slices.Contains(registry.Names(), *cc) {
				log.Error("unknown congestion controller", "cc", *cc)
				os.Exit(2)
			}
			ctrl = newController(*cc)
		}
		mux, err := transport.ListenMux(*udpAddr, transport.MuxConfig{Logger: log})
		if err != nil {
			fail("mux", err)
		}
		defer mux.Close()
		log.Info("mux listening", "addr", mux.LocalAddr())
		cert, err := transport.GenerateCertificate()
		if err != nil {
			fail("certificate", err)
		}
		log.Info("DTLS certificate", "fingerprint", cert.Fingerprint())
		cfg := transport.Config{Mux: mux, Certificate: cert, IncludeLoopback: *loopback}
		if *nat1to1 != "" {
			for _, s := range strings.Split(*nat1to1, ",") {
				a, err := netip.ParseAddr(strings.TrimSpace(s))
				if err != nil {
					fail("nat1to1", err)
				}
				cfg.PublicAddrs = append(cfg.PublicAddrs, a)
			}
		}
		h = newSFU(log, newTransport(cfg), ctrl)
	default:
		log.Error("unknown handler", "handler", *handler)
		os.Exit(2)
	}

	log.Info("serving", "url", "http://"+*httpAddr)
	if err := http.ListenAndServe(*httpAddr, newMux(http.FS(static), h, log)); err != nil {
		fail("http server", err)
	}
}

// newTransport returns a factory for transports sharing cfg.
func newTransport(cfg transport.Config) func(*slog.Logger) (transportConn, error) {
	return func(log *slog.Logger) (transportConn, error) {
		c := cfg
		c.Logger = log
		t, err := transport.New(c)
		if err != nil {
			return nil, err
		}
		return t, nil
	}
}

// newController returns the constructor of the registered controller name.
func newController(name string) rtpcc.NewControllerFunc {
	return func(cfg cca.Config) cca.Controller {
		c, _ := registry.New(name, cfg)
		return c
	}
}
