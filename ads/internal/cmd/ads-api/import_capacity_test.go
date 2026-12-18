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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *importFixture) hold(sql string, args ...any) pgx.Tx {
	f.t.Helper()
	tx, err := f.db.Begin(f.ctx)
	require.NoError(f.t, err)
	f.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = tx.Rollback(ctx)
	})
	_, err = tx.Exec(f.ctx, sql, args...)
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
	go func() { defer close(call.done); call.response = postBatch(ctx, h, f.owner, key, body) }()
	f.t.Cleanup(func() { cancel(); call.wait(f.t) })
	return call
}
func (c *batchCall) wait(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case <-c.done:
		return c.response
	case <-time.After(3 * time.Second):
		t.Fatal("request did not finish")
		return nil
	}
}

func excess(t *testing.T, s *httptest.Server) {
	t.Helper()
	const oversize = "Expect: 100-continue\r\nIdempotency-Key: bad/key\r\nContent-Length: 1048577\r\n\r\n"
	for _, tc := range []struct {
		owner, body string
		status      int
	}{
		{batchOwner, "Content-Length: 42\r\n\r\n{", 503},
		{batchOwner, "Transfer-Encoding: chunked\r\n\r\n2a\r\n{", 503},
		{batchOwner, "Expect: 100-continue\r\nContent-Length: 42\r\n\r\n", 503},
		{batchOwner, oversize, 503},
		{" ", oversize, 401},
	} {
		c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
		require.NoError(t, err)
		defer c.Close()
		require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
		_, err = fmt.Fprintf(c, "POST /ads/import HTTP/1.1\r\nHost: localhost\r\nAuthorization: %s\r\n%s", fixtureHeader(tc.owner), tc.body)
		require.NoError(t, err)
		wire, err := io.ReadAll(c)
		require.NoError(t, err, "excess upload stalled")
		resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), nil)
		require.NoError(t, err)
		require.Equal(t, tc.status, resp.StatusCode)
		if tc.status == 503 {
			require.Equal(t, []string{"1"}, resp.Header.Values("Retry-After"))
		} else {
			require.Empty(t, resp.Header.Values("Retry-After"))
		}
		require.True(t, resp.Close)
		_, body, ok := bytes.Cut(wire, []byte("\r\n\r\n"))
		require.True(t, ok)
		require.Empty(t, body)
		require.NoError(t, resp.Body.Close())
	}
}

func TestImportReadIsolationPostgres(t *testing.T) {
	f := setupImport(t)
	users := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"user_id":%q,"nickname":"Pat"}`, batchOwner)
	}))
	defer users.Close()
	h := Config{IdentityURL: users.URL}.router(fixtureIdentity, f.pool(f.db.Config().Copy()))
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
	f := setupManual(t)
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
	ids := f.submit("again", batchJSON, 201)
	fill := func(whileFull func()) {
		t.Helper()
		var uploads []net.Conn
		defer func() {
			for _, c := range uploads {
				_ = c.Close()
			}
		}()
		for i := range 8 {
			if i == 2 && whileFull != nil {
				f.replay("again", batchJSON, ids)
			}
			c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
			require.NoError(t, err)
			uploads = append(uploads, c)
			require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
			body := "Content-Length: 42\r\n\r\n{"
			if i%2 == 1 {
				body = "Transfer-Encoding: chunked\r\n\r\n2a\r\n{"
			}
			_, err = fmt.Fprintf(c, "POST /ads/import?stall HTTP/1.1\r\nHost: localhost\r\nAuthorization: %s\r\nExpect: 100-continue\r\n%s", fixtureHeader(f.owner), body)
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
		r.Header.Set("Authorization", fixtureHeader(f.owner))
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		require.Equal(t, 201, w.Code)
		require.Equal(t, "manual", f.rows()[2].Title)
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
		persistedAd{batch[0], "bike", 9007199254740993, "photo", f.owner},
		persistedAd{batch[1], "desk", -1, "", f.owner}), f.rows())
}

type queryTrace struct {
	beforeUpdate func(uint32)
	mu           sync.Mutex
	cmds         []string
	failures     []string
}
type queryTag struct{}

func (tr *queryTrace) TraceQueryStart(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	fields := strings.Fields(strings.ToLower(d.SQL))
	cmd := fields[0]
	if cmd == "with" && strings.Contains(d.SQL, "INSERT INTO ads") {
		cmd = "insert ads"
	}
	if cmd == "insert" {
		cmd += " " + fields[2]
	}
	if cmd == "update" {
		cmd += " " + fields[1]
	}
	tr.mu.Lock()
	tr.cmds = append(tr.cmds, cmd)
	tr.mu.Unlock()
	if cmd == "update import_receipts" && tr.beforeUpdate != nil {
		tr.beforeUpdate(c.PgConn().PID())
	}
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
	t.Run("keyed", func(t *testing.T) { receiptLock(t, false) })
	t.Run("finalize", func(t *testing.T) { receiptLock(t, true) })
	t.Run("unkeyed", func(t *testing.T) {
		f := setupImport(t)
		trace := new(queryTrace)
		cfg := f.db.Config().Copy()
		cfg.Tracer = trace
		cfg.RuntimeParams["lock_timeout"] = "750ms"
		h, events := f.loggingRouter(cfg)
		defer func() { assert.Empty(t, events) }()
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

func receiptLock(t *testing.T, finalize bool) {
	f := setupImport(t)
	before := f.snapshot()
	trace := new(queryTrace)
	cfg := f.db.Config().Copy()
	cfg.RuntimeParams["lock_timeout"] = "1s"
	cfg.Tracer = trace
	h, events := f.loggingRouter(cfg)
	defer func() { assert.Empty(t, events) }()
	ready := make(chan uint32, 1)
	release := make(chan struct{})
	blocker := f.hold("SET LOCAL lock_timeout='2s'")
	if finalize {
		var location string
		require.NoError(t, f.db.QueryRow(f.ctx, `SELECT spcname FROM pg_database JOIN pg_tablespace ON dattablespace=pg_tablespace.oid WHERE datname=current_database()`).Scan(&location))
		require.Equal(t, "pg_default", location, "the cleanup index must stay in the disposable database's default tablespace")
		trace.beforeUpdate = func(pid uint32) {
			ready <- pid
			select {
			case <-release:
			case <-time.After(4 * time.Second):
			}
		}
	} else {
		f.exec(`INSERT INTO import_receipts(owner_id,key_hash,request_hash,item_count) VALUES($1,sha256('busy'::bytea),sha256('data'::bytea),2)`, batchOwner)
	}
	run := f.start(h, "busy", batchJSON, 8*time.Second)
	failed := "insert import_receipts 55P03"
	if finalize {
		var pid uint32
		select {
		case pid = <-ready:
		case <-time.After(2 * time.Second):
			t.Fatal("missing receipt UPDATE")
		}
		// PostgreSQL 16 can acquire the index lock after an untargeted
		// ON CONFLICT. The transaction rolls back this no-op DDL.
		_, err := blocker.Exec(f.ctx, "ALTER INDEX import_receipts_completed SET TABLESPACE pg_default")
		close(release)
		require.NoError(t, err, "could not establish the cleanup-index contention fixture")
		f.waiters(1)
		var waiting bool
		require.NoError(t, f.db.QueryRow(f.ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE pid=$1 AND relation='import_receipts_completed'::regclass AND NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting))
		require.True(t, waiting)
		failed = "update import_receipts 55P03"
	} else {
		f.waiters(1)
	}
	w := run.wait(t)
	require.Equal(t, []string{failed}, trace.failures)
	require.NotContains(t, trace.cmds, "commit")
	if finalize {
		require.Contains(t, trace.cmds, "insert ads")
	}
	resultIDs(t, w, 503)
	f.waiters(0)
	if finalize {
		// A third session would wait on the index when planning this read.
		require.Equal(t, before, f.snapshot())
	} else {
		observer, err := pgx.ConnectConfig(f.ctx, f.db.Config().Copy())
		require.NoError(t, err)
		defer observer.Close(f.ctx)
		independent := *f
		independent.db = observer
		require.Equal(t, before, independent.snapshot())
	}
	require.NoError(t, blocker.Rollback(f.ctx))
	require.Equal(t, before, f.snapshot())
	trace.beforeUpdate = nil
	ids := resultIDs(t, postBatch(f.ctx, h, batchOwner, "busy", batchJSON), 201)
	f.checkBatch(ids)
	f.replay("busy", batchJSON, ids)
}

func TestConcurrentImportPostgres(t *testing.T) {
	for _, scenario := range []string{"identical", "conflict", "cancel_holder", "timeout_waiter"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupImport(t)
			cfg := f.db.Config().Copy()
			cfg.RuntimeParams["default_transaction_isolation"] = "repeatable read"
			cfg.AfterConnect = func(ctx context.Context, c *pgconn.PgConn) error {
				result, err := c.Exec(ctx, "SHOW default_transaction_isolation").ReadAll()
				if err != nil {
					return err
				}
				if string(result[0].Rows[0][0]) != "repeatable read" {
					return errors.New("wrong isolation fixture")
				}
				return nil
			}
			left, right := Config{}.router(fixtureIdentity, f.pool(cfg)), Config{}.router(fixtureIdentity, f.pool(cfg.Copy()))
			before := f.snapshot()
			blocker := f.hold("LOCK TABLE ads IN SHARE MODE")
			first := f.start(left, "race", batchJSON, 8*time.Second)
			f.waiters(1)
			body, budget := batchJSON, 8*time.Second
			if scenario == "conflict" {
				body = "{}"
			}
			if scenario == "timeout_waiter" {
				budget = time.Second
			}
			second := f.start(right, "race", body, budget)
			require.Eventually(t, func() bool {
				var found bool
				err := f.db.QueryRow(f.ctx, `SELECT EXISTS (
      SELECT FROM pg_locks waiting JOIN pg_locks holder ON holder.pid=ANY(pg_blocking_pids(waiting.pid))
      WHERE NOT waiting.granted AND waiting.locktype='transactionid' AND NOT holder.granted
      AND holder.relation='ads'::regclass AND pg_backend_pid()=ANY(pg_blocking_pids(holder.pid)))`).Scan(&found)
				return err == nil && found
			}, 2*time.Second, 10*time.Millisecond, "waiter must block on the first receipt")
			require.Equal(t, before, f.snapshot())
			if scenario == "timeout_waiter" {
				resultIDs(t, second.wait(t), 503)
			}
			if scenario == "cancel_holder" {
				first.cancel()
				resultIDs(t, first.wait(t), 503)
				f.waiters(1)
			}
			require.NoError(t, blocker.Rollback(f.ctx))
			winner := first
			if scenario == "cancel_holder" {
				winner = second
			}
			ids := resultIDs(t, winner.wait(t), 201)
			switch scenario {
			case "identical":
				require.Equal(t, ids, resultIDs(t, second.wait(t), 201))
			case "conflict":
				resultIDs(t, second.wait(t), 409)
			}
			f.checkBatch(ids)
			f.countReceipts(1)
			f.replay("race", batchJSON, ids)
		})
	}
}
