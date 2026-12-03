// Command shiki runs Shiki as a standalone server.
//
//	shiki [flags]                     serve
//	shiki restore -data DIR ARCHIVE   put a server backup back, offline
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/MERURUXD/shiki"
	"github.com/MERURUXD/shiki/internal/snapshot"
)

func main() {
	var err error
	if len(os.Args) > 1 && os.Args[1] == "restore" {
		err = restore(os.Args[2:])
	} else {
		err = serve()
	}
	if err != nil {
		slog.Error("shiki exited", "err", err)
		os.Exit(1)
	}
}

const dataDirHelp = "data directory (if its parent is read-only, pre-create a writable .<name>.shiki.lock there)"

// restore runs with the server stopped: it moves the data directory
// aside and unpacks the archive in its place.
func restore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	dataDir := fs.String("data", "data", "data directory to restore into (its parent must be writable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: shiki restore -data DIR ARCHIVE")
	}
	aside, err := snapshot.Restore(context.Background(), fs.Arg(0), *dataDir)
	if err != nil {
		return err
	}
	if aside != "" {
		slog.Info("previous data directory kept, with its backups", "path", aside)
	}
	slog.Info("server backup restored; downloads and the image cache start empty", "data", *dataDir)
	return nil
}

func serve() error {
	addr := flag.String("listen", "127.0.0.1:4580", "HTTP listen address")
	dataDir := flag.String("data", "data", dataDirHelp)
	flag.Parse()

	srv, err := shiki.New(context.Background(), shiki.Options{DataDir: *dataDir})
	if err != nil {
		return err
	}
	defer srv.Close()

	// SIGTERM is what containers and service managers send to stop us.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Handlers hold serving for reading, and shutdown takes it for
	// writing, so the server is closed only once no handler runs or ever
	// will again.
	var serving sync.RWMutex
	h := srv.Handler()
	// No ReadTimeout or WriteTimeout: backup uploads and downloads may
	// rightly take long, and event streams stay open. JSON bodies get
	// their own read deadline in the API.
	hs := &http.Server{
		Addr: *addr,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serving.RLock()
			defer serving.RUnlock()
			h.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	hs.RegisterOnShutdown(srv.CloseStreams)
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	slog.Info("shiki listening", "addr", *addr)

	if err := waitForShutdown(ctx, stop, errc); err != nil {
		return err
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = hs.Shutdown(shutdownCtx)
	if err != nil {
		// Requests still running get their connections closed, which ends
		// their contexts, and a little longer to return before the
		// database closes under them.
		hs.Close()
	}
	drained := make(chan struct{})
	go func() {
		serving.Lock()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		slog.Warn("closing with requests still running")
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func waitForShutdown(ctx context.Context, stop context.CancelFunc, errc <-chan error) error {
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		// A second signal should still stop a stalled graceful shutdown.
		stop()
		return nil
	}
}
