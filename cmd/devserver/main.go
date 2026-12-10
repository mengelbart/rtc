// Command devserver is the development signaling server and browser test page.
package main

import (
	"embed"
	"flag"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
)

//go:embed static
var staticFiles embed.FS

func main() {
	httpAddr := flag.String("http", "localhost:8080", "HTTP listen address")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Error("static files", "err", err)
		os.Exit(1)
	}
	h := &logHandler{log: log}

	log.Info("serving", "url", "http://"+*httpAddr)
	if err := http.ListenAndServe(*httpAddr, newMux(http.FS(static), h, log)); err != nil {
		log.Error("http server", "err", err)
		os.Exit(1)
	}
}
