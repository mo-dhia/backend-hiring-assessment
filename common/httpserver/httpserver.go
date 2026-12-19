package httpserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		// Keep accept errors and panic reports independent of the
		// application logger's mutex. Never discard overlapping reports.
		ErrorLog: log.New(os.Stderr, "", log.LstdFlags),
	}
}

// Run serves handler until cancellation, SIGINT or SIGTERM, then allows five
// seconds for in-flight requests to finish.
func Run(ctx context.Context, addr string, handler http.Handler) error {
	return run(ctx, addr, handler, (*http.Server).ListenAndServe)
}

func run(ctx context.Context, addr string, handler http.Handler, serve func(*http.Server) error) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	server := newServer(addr, handler)
	serverErrors := make(chan error, 1)
	go func() {
		slog.Info("listening", "address", addr)
		serverErrors <- serve(server)
	}()

	select {
	case err := <-serverErrors:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("unable to serve: %w", err)
		}

		return nil
	case <-ctx.Done():
		// A blocked log writer must not delay the start of graceful shutdown.
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("unable to shut down gracefully: %w", err)
	}

	return nil
}
