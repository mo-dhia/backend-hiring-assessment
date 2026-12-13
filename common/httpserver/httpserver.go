package httpserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// net/http logs temporary accept errors before retrying. Shutdown waits for
// that loop, so a slow sink must not hold it up. Keep at most one write
// in flight per server and drop overlapping diagnostics, including panics.
type serverLog struct {
	mu sync.Mutex
}

func (w *serverLog) Write(p []byte) (int, error) {
	if !w.mu.TryLock() {
		return len(p), nil
	}
	// Take ownership before the caller reuses its buffer.
	go func(line string) {
		defer w.mu.Unlock()
		log.Print(line)
	}(string(p))
	return len(p), nil
}

func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          log.New(&serverLog{}, "", 0),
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
