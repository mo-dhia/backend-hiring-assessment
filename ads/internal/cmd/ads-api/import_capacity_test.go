package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func (f *importFixture) hold(sql string) pgx.Tx {
	f.t.Helper()
	tx, err := f.db.Begin(f.ctx)
	require.NoError(f.t, err)
	f.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = tx.Rollback(ctx)
	})
	_, err = tx.Exec(f.ctx, sql)
	require.NoError(f.t, err)
	return tx
}

// pg_blocking_pids observes the actual lock dependency, including sessions
// queued behind a conflicting writer. Poll only to synchronize with the server.
func (f *importFixture) waiters(n int) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		var found int
		err := f.db.QueryRow(f.ctx, `SELECT count(distinct pid) FROM pg_locks WHERE
  NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid))`).Scan(&found)
		return err == nil && found == n
	}, 3*time.Second, 10*time.Millisecond, "expected %d blocked sessions", n)
}

type batchCall struct {
	cancel   context.CancelFunc
	done     chan struct{}
	response *httptest.ResponseRecorder
}

func (f *importFixture) start(h http.Handler, key, body string, budget time.Duration) *batchCall {
	ctx, cancel := context.WithTimeout(f.ctx, budget)
	call := &batchCall{cancel: cancel, done: make(chan struct{})}
	go func() { defer close(call.done); call.response = postBatch(ctx, h, batchOwner, key, body) }()
	f.t.Cleanup(func() { cancel(); call.wait(f.t) })
	return call
}
func (c *batchCall) wait(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case <-c.done:
		return c.response
	case <-time.After(3 * time.Second):
		t.Fatal("import did not finish")
		return nil
	}
}

func excess(t *testing.T, s *httptest.Server) {
	t.Helper()
	for _, body := range []string{"Content-Length: 42\r\n\r\n{", "Transfer-Encoding: chunked\r\n\r\n2a\r\n{", "Expect: 100-continue\r\nContent-Length: 42\r\n\r\n"} {
		c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
		require.NoError(t, err)
		defer c.Close()
		require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
		_, err = fmt.Fprintf(c, "POST /ads/import HTTP/1.1\r\nHost: localhost\r\nAuthorization: %s\r\n%s", batchOwner, body)
		require.NoError(t, err)
		wire, err := io.ReadAll(c)
		require.NoError(t, err, "excess upload stalled")
		resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), nil)
		require.NoError(t, err)
		require.Equal(t, 503, resp.StatusCode)
		require.Equal(t, "1", resp.Header.Get("Retry-After"))
		require.True(t, resp.Close)
		require.True(t, bytes.HasSuffix(wire, []byte("\r\n\r\n")))
		require.NoError(t, resp.Body.Close())
	}
}

func TestImportReadIsolationPostgres(t *testing.T) {
	f := setupImport(t)
	users := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"user_id":%q,"nickname":"Pat"}`, batchOwner)
	}))
	defer users.Close()
	h := Config{IdentityURL: users.URL}.router(f.pool(f.db.Config().Copy()))
	s := httptest.NewServer(h)
	defer s.Close()
	client := s.Client()
	client.Timeout = time.Second
	measure := func(phase string) {
		t.Helper()
		for _, path := range []string{"/ads", "/ads/1"} {
			var times []time.Duration
			for range 20 {
				start := time.Now()
				resp, err := client.Get(s.URL + path)
				require.NoError(t, err)
				data, err := io.ReadAll(resp.Body)
				require.NoError(t, resp.Body.Close())
				require.NoError(t, err)
				times = append(times, time.Since(start))
				require.Equal(t, 200, resp.StatusCode)
				if path == "/ads" {
					require.Equal(t, 3, bytes.Count(data, []byte(`"price_cents"`)))
					require.Contains(t, string(data), `"id":4294967297`)
				} else {
					require.Contains(t, string(data), `"username":"Pat"`)
				}
			}
			slices.Sort(times)
			t.Logf("%s %s n=20 p50=%v p95=%v max=%v", phase, path, times[9], times[18], times[19])
			require.Less(t, times[19], time.Second)
		}
	}
	measure("baseline")
	before := f.snapshot()
	blocker := f.hold("LOCK TABLE ads IN SHARE MODE")
	a := f.start(h, "", batchJSON, 15*time.Second)
	b := f.start(h, "", batchJSON, 15*time.Second)
	f.waiters(2)
	excess(t, s)
	for range 12 {
		ctx, cancel := context.WithTimeout(f.ctx, time.Second)
		w := postBatch(ctx, h, batchOwner, "", batchJSON)
		require.NoError(t, ctx.Err(), "excess import queued")
		cancel()
		resultIDs(t, w, 503)
	}
	measure("during inserts")
	f.waiters(2)
	a.cancel()
	b.cancel()
	resultIDs(t, a.wait(t), 503)
	resultIDs(t, b.wait(t), 503)
	f.waiters(0)
	require.Equal(t, before, f.snapshot())
	f.checkBatch(f.recoverWrites(h, blocker, ""))
}

// Block two new imports on the same router. A single successful retry would
// also succeed if the first timeout had permanently consumed one permit.
func (f *importFixture) recoverWrites(h http.Handler, blocker pgx.Tx, key string) []int64 {
	f.t.Helper()
	before := f.snapshot()
	retry := f.start(h, key, batchJSON, 10*time.Second)
	other := f.start(h, "", batchJSON, 10*time.Second)
	f.waiters(2)
	other.cancel()
	resultIDs(f.t, other.wait(f.t), 503)
	f.waiters(1)
	require.Equal(f.t, before, f.snapshot(), "recovery published rows before lock release")
	require.NoError(f.t, blocker.Rollback(f.ctx))
	return resultIDs(f.t, retry.wait(f.t), 201)
}

func TestManualDuringImportPostgres(t *testing.T) {
	f := setupImport(t)
	// Observe the handlers returning, since closing a client socket alone
	// does not guarantee its upload permit has been released.
	finished := make(chan struct{}, 8)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.router.ServeHTTP(w, r)
		if r.URL.RawQuery == "stall" {
			finished <- struct{}{}
		}
	}))
	defer s.Close()
	fill := func(whileFull func()) {
		t.Helper()
		var uploads []net.Conn
		defer func() {
			for _, c := range uploads {
				_ = c.Close()
			}
		}()
		for i := range 8 {
			c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
			require.NoError(t, err)
			uploads = append(uploads, c)
			require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
			body := "Content-Length: 42\r\n\r\n{"
			if i%2 == 1 {
				body = "Transfer-Encoding: chunked\r\n\r\n2a\r\n{"
			}
			_, err = fmt.Fprintf(c, "POST /ads/import?stall HTTP/1.1\r\nHost: localhost\r\nAuthorization: %s\r\nExpect: 100-continue\r\n%s", batchOwner, body)
			require.NoError(t, err)
			interim, err := http.ReadResponse(bufio.NewReader(c), nil)
			require.NoError(t, err)
			require.Equal(t, 100, interim.StatusCode, "upload slot %d unavailable", i+1)
			require.NoError(t, interim.Body.Close())
		}
		if whileFull != nil {
			whileFull()
		}
	}
	join := func() {
		t.Helper()
		timeout := time.After(3 * time.Second)
		for range 8 {
			select {
			case <-finished:
			case <-timeout:
				t.Fatal("stalled upload handlers did not return")
			}
		}
	}
	fill(func() {
		excess(t, s)
		r := httptest.NewRequestWithContext(f.ctx, "POST", "/ads", strings.NewReader(`{"title":"manual","price_cents":12,"photo_url":""}`))
		r.Header.Set("Authorization", batchOwner)
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		require.Equal(t, 201, w.Code)
		require.Equal(t, "manual", f.rows()[0].Title)
	})
	join()
	before := f.snapshot()
	fill(nil)
	join()
	require.Equal(t, before, f.snapshot(), "interrupted uploads changed stored data")
	blocker := f.hold("LOCK TABLE ads IN SHARE MODE")
	saved := f.rows()
	batch := f.recoverWrites(f.router, blocker, "")
	require.Len(t, batch, 2)
	require.Equal(t, append(saved,
		persistedAd{batch[0], "bike", 9007199254740993, "photo", batchOwner},
		persistedAd{batch[1], "desk", -1, "", batchOwner}), f.rows())
}

type queryTrace struct {
	mu       sync.Mutex
	cmds     []string
	failures []string
}
type queryTag struct{}

func (tr *queryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	fields := strings.Fields(strings.ToLower(d.SQL))
	cmd := fields[0]
	if cmd == "insert" {
		cmd += " " + fields[2]
	}
	if cmd == "update" {
		cmd += " " + fields[1]
	}
	tr.mu.Lock()
	tr.cmds = append(tr.cmds, cmd)
	tr.mu.Unlock()
	return context.WithValue(ctx, queryTag{}, cmd)
}
func (tr *queryTrace) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	var pgErr *pgconn.PgError
	if errors.As(d.Err, &pgErr) {
		tr.mu.Lock()
		tr.failures = append(tr.failures, ctx.Value(queryTag{}).(string)+" "+pgErr.Code)
		tr.mu.Unlock()
	}
}

func TestImportInsertLockPostgres(t *testing.T) {
	t.Run("unkeyed", func(t *testing.T) {
		f := setupImport(t)
		trace := new(queryTrace)
		cfg := f.db.Config().Copy()
		cfg.Tracer = trace
		cfg.RuntimeParams["lock_timeout"] = "750ms"
		h := Config{}.router(f.pool(cfg))
		before := f.snapshot()
		blocker := f.hold("LOCK TABLE ads IN SHARE MODE")
		run := f.start(h, "", batchJSON, 8*time.Second)
		f.waiters(1)
		w := run.wait(t)
		require.Equal(t, []string{"insert ads 55P03"}, trace.failures)
		require.NotContains(t, trace.cmds, "commit")
		resultIDs(t, w, 503)
		f.waiters(0)
		require.Equal(t, before, f.snapshot())
		require.NoError(t, blocker.Rollback(f.ctx))
		require.Equal(t, before, f.snapshot())
		f.checkBatch(resultIDs(t, postBatch(f.ctx, h, batchOwner, "", batchJSON), 201))
	})
}
