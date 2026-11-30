// Command shiki runs Shiki as a standalone server.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/MERURUXD/shiki"
)

func main() {
	if err := run(); err != nil {
		slog.Error("shiki exited", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("listen", "127.0.0.1:4580", "HTTP listen address")
	dataDir := flag.String("data", "data", "data directory")
	cacheMB := flag.Int64("image-cache-mb", 1024, "image cache size in MiB")
	flag.Parse()

	srv, err := shiki.New(context.Background(), shiki.Options{DataDir: *dataDir, ImageCacheSize: *cacheMB << 20})
	if err != nil {
		return err
	}
	defer srv.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	hs := &http.Server{Addr: *addr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	hs.RegisterOnShutdown(srv.CloseStreams)
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	slog.Info("shiki listening", "addr", *addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hs.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
