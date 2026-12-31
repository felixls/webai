// Package cmd holds the server entry point: flag registration, signal
// handling and graceful shutdown, following the memento/moneyflow layout.
package cmd

import (
	"context"
	"flag"
	"io/fs"
	"log"

	"github.com/felixls/webai/config"
	"github.com/felixls/webai/internal/server"
)

// Server registers the webai flags, parses them and runs the HTTP server
// until ctx is cancelled, then shuts down gracefully. web is the embedded
// web/ filesystem served at "/".
func Server(ctx context.Context, web fs.FS) error {
	cfg := config.Config{}
	config.RegisterFlags(&cfg)
	flag.Parse()

	if cfg.Cmd != "" {
		log.Printf("webai listening on %s, command backend %q", cfg.Listen, cfg.Cmd)
	} else {
		log.Printf("webai listening on %s, engine %s", cfg.Listen, cfg.Engine)
	}

	srv := server.NewServer(cfg, web)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Start(ctx) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		log.Println("shutting down")
		return <-serveErr
	}
}
