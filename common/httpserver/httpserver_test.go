package httpserver

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// The process logger serializes writes. Block the first matching record
// while it holds that lock, and inspect the output only after writers exit.
type blockedLog struct {
	bytes.Buffer
	match   string
	entered chan struct{}
	release func()
	block   func()
}

func captureLog(t *testing.T, match string) *blockedLog {
	t.Helper()
	output, prefix, flags := log.Writer(), log.Prefix(), log.Flags()
	t.Cleanup(func() {
		log.SetOutput(output)
		log.SetPrefix(prefix)
		log.SetFlags(flags)
	})
	entered, resume := make(chan struct{}), make(chan struct{})
	sink := &blockedLog{
		match:   match,
		entered: entered,
		release: sync.OnceFunc(func() { close(resume) }),
		block: sync.OnceFunc(func() {
			close(entered)
			<-resume
		}),
	}
	log.SetOutput(sink)
	log.SetPrefix("process: ")
	log.SetFlags(0)
	return sink
}

func (l *blockedLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(l.match)) {
		l.block()
	}
	return l.Buffer.Write(p)
}

func TestServerErrorLog(t *testing.T) {
	// A blocked mutex prevents synctest's clock from advancing.
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	synctest.Test(t, func(t *testing.T) {
		sink := captureLog(t, "")
		defer sink.release()
		logger := newServer("", nil).ErrorLog
		require.NotNil(t, logger)
		require.Zero(t, logger.Flags(), "duplicate log formatting")
		require.Empty(t, logger.Prefix(), "duplicate log formatting")

		first := []byte("first diagnostic\n")
		n, err := logger.Writer().Write(first)
		first[0] = 'X' // A log.Logger may reuse its buffer as soon as Write returns.
		require.NoError(t, err)
		require.Equal(t, len(first), n)
		select {
		case <-sink.entered:
		case <-time.After(time.Second):
			t.Fatal("missing first diagnostic")
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 16 {
				logger.Print("overlap")
			}
		}()
		select {
		case <-done:
		case <-deadline.C:
			sink.release()
			synctest.Wait()
			t.Fatal("overlapping diagnostic blocked")
		}
		sink.release()
		synctest.Wait()
		require.NotContains(t, sink.String(), "overlap", "queued overlapping diagnostic")
		require.Equal(t, "process: first diagnostic\n", sink.String(), "incomplete first diagnostic")

		logger.Print("recovered")
		synctest.Wait()
		require.Equal(t, "process: first diagnostic\nprocess: recovered\n", sink.String(), "missing recovery diagnostic")
	})
}

// The second error exercises retry while the first diagnostic is still blocked.
type retryListener struct {
	net.Listener
	failure   error
	remaining int
	retried   chan struct{}
}

func (l *retryListener) Accept() (net.Conn, error) {
	if l.remaining > 0 {
		l.remaining--
		return nil, l.failure
	}
	select {
	case <-l.retried:
	default:
		close(l.retried)
	}
	return l.Listener.Accept()
}

func await[T any](t *testing.T, ch <-chan T, failure string) T {
	t.Helper()
	var result T
	select {
	case result = <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal(failure)
	}
	return result
}

func TestAcceptDuringBlockedWarning(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	failure := &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
	l := &retryListener{Listener: listener, failure: failure, remaining: 2, retried: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	sink := captureLog(t, "seller username unavailable")
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan *http.Server, 1)
	served, stopped := make(chan error, 1), make(chan error, 1)
	serveDone := make(chan struct{})
	var workers sync.WaitGroup
	var server *http.Server
	finish := sync.OnceFunc(func() {
		sink.release()
		cancel()
		l.Close()
		workers.Wait()
		await(t, serveDone, "serve callback did not return")
		// The server does not wait for logging. Join its last write before
		// restoring process logging, even when an assertion fails.
		if server != nil && server.ErrorLog != nil {
			if w, ok := server.ErrorLog.Writer().(*serverLog); ok {
				require.Eventually(t, func() bool {
					if !w.mu.TryLock() {
						return false
					}
					w.mu.Unlock()
					return true
				}, 3*time.Second, time.Millisecond, "diagnostic did not finish")
			}
		}
	})
	defer finish()

	workers.Go(func() {
		stopped <- run(ctx, addr, mux, func(s *http.Server) error {
			defer close(serveDone)
			started <- s
			select {
			case <-sink.entered:
			case <-ctx.Done():
			}
			err := s.Serve(l)
			served <- err
			return err
		})
	})
	server = await(t, started, "server did not start")
	require.Equal(t, addr, server.Addr)
	require.Same(t, mux, server.Handler)
	require.Equal(t, 5*time.Second, server.ReadHeaderTimeout)
	workers.Go(func() { slog.Warn("seller username unavailable") })
	await(t, sink.entered, "warning did not reach logger")
	await(t, l.retried, "listener did not retry")
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + "/health")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	cancel()
	require.ErrorIs(t, await(t, served, "accept loop stalled"), http.ErrServerClosed)
	require.NoError(t, await(t, stopped, "shutdown stalled"))
	finish()
	want := fmt.Sprintf("process: http: Accept error: %v; retrying in 5ms\n", failure)
	require.Equal(t, 1, strings.Count(sink.String(), "http: Accept error:"))
	require.True(t, strings.HasSuffix(sink.String(), want), "incomplete accept diagnostic: %q", sink.String())
}

func TestShutdownDrainsActiveRequest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	started, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})

	ctx, cancel := context.WithCancel(t.Context())
	closed, stopped := make(chan error, 1), make(chan error, 1)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer listener.Close()
	defer cancel()
	defer finish()
	addr := listener.Addr().String()
	workers.Go(func() {
		stopped <- run(ctx, addr, handler, func(s *http.Server) error {
			err := s.Serve(listener)
			closed <- err
			return err
		})
	})
	workers.Go(func() {
		client := http.Client{Timeout: 9 * time.Second}
		resp, err := client.Get("http://" + addr)
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("unexpected response: %s", resp.Status)
		}
	})

	await(t, started, "handler did not start")
	cancel()
	require.ErrorIs(t, await(t, closed, "listener did not close"), http.ErrServerClosed)
	// Keep the handler active beyond three seconds of the five-second grace
	// period. Leave room for net/http to observe the completed request.
	select {
	case err := <-stopped:
		t.Fatalf("shutdown returned while the handler was active: %v", err)
	case <-time.After(3500 * time.Millisecond):
	}
	finish()
	require.NoError(t, await(t, stopped, "shutdown did not finish"))
}
