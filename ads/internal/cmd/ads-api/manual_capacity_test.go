package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/postgres"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

// Park a handler between statements, outside the server's lock timeout.
type manualBarrier struct {
	t       *testing.T
	entered chan uint32
	release chan struct{}
	once    sync.Once
}

func barrier(t *testing.T) *manualBarrier {
	b := &manualBarrier{t: t, entered: make(chan uint32, 10), release: make(chan struct{})}
	t.Cleanup(b.open)
	return b
}

func (b *manualBarrier) open() { b.once.Do(func() { close(b.release) }) }
func (b *manualBarrier) hold(pid uint32) {
	select {
	case <-b.release:
		return
	default:
	}
	b.entered <- pid
	select {
	case <-b.release:
	case <-time.After(7 * time.Second):
		b.t.Error("manual transaction barrier timed out")
	}
}

func (b *manualBarrier) wait(n int) []uint32 {
	b.t.Helper()
	deadline := time.After(4 * time.Second)
	var ids []uint32
	for len(ids) < n {
		select {
		case pid := <-b.entered:
			ids = append(ids, pid)
		case <-deadline:
			b.t.Fatalf("only %d of %d calls reached manual transaction barrier", len(ids), n)
		}
	}
	return ids
}

func (f *importFixture) observeSessions(ids []uint32) {
	f.t.Helper()
	var n int
	require.NoError(f.t, f.db.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity
	  WHERE pid=ANY($1::int[]) AND state='idle in transaction'`, ids).Scan(&n))
	require.Equal(f.t, len(ids), n, "expected distinct in-transaction backends")
}

func (f *importFixture) manualPool(trace *manualTrace) (Config, *postgres.DAO, *sql.DB) {
	cfg := f.db.Config().Copy()
	cfg.Tracer = trace
	db := stdlib.OpenDB(*cfg)
	store, err := postgres.NewWithDB(f.ctx, db)
	require.NoError(f.t, err)
	f.t.Cleanup(func() {
		assert.Zero(f.t, trace.lockErrors.Load(), "unexpected manual lock timeout")
		assert.NoError(f.t, store.Close())
	})
	users := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"user_id":%q,"nickname":"Pat"}`, batchOwner)
	}))
	f.t.Cleanup(users.Close)
	return Config{IdentityURL: users.URL}, store, db
}

func (f *importFixture) manualWave(h http.Handler) []*batchCall {
	var calls []*batchCall
	for i := range 5 {
		// Reuse the same five owners on each wave within this fixture.
		owner := fmt.Sprintf("%s%d", f.owner[:len(f.owner)-1], i)
		calls = append(calls, f.startManual(h, owner))
	}
	return calls
}

func (f *importFixture) readers(h http.Handler) func() {
	f.t.Helper()
	var calls []*batchCall
	for _, path := range []string{"/ads", "/ads/1"} {
		ctx, cancel := context.WithTimeout(f.ctx, 4*time.Second)
		call := &batchCall{cancel: cancel, done: make(chan struct{}), response: httptest.NewRecorder()}
		go func() {
			defer close(call.done)
			h.ServeHTTP(call.response, httptest.NewRequestWithContext(ctx, "GET", path, nil))
		}()
		f.t.Cleanup(func() { cancel(); call.wait(f.t) })
		calls = append(calls, call)
	}
	return func() {
		f.t.Helper()
		for i, call := range calls {
			w := call.wait(f.t)
			require.Equal(f.t, 200, w.Code)
			require.Contains(f.t, w.Body.String(), `"title":"chair"`)
			if i == 0 {
				require.Contains(f.t, w.Body.String(), `"id":4294967297`)
			} else {
				require.Contains(f.t, w.Body.String(), `"username":"Pat"`)
			}
		}
	}
}

func (f *importFixture) excessManual(h http.Handler) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, time.Second)
	defer cancel()
	w := postManual(ctx, h, manualOwner())
	require.NoError(f.t, ctx.Err(), "excess manual write queued")
	require.EqualValues(f.t, 1, manualResult(f.t, w, 503))
	for _, tc := range []struct {
		owner  string
		status int
	}{{"", 401}, {f.owner, 400}} {
		r := httptest.NewRequestWithContext(ctx, "POST", "/ads", strings.NewReader("{"))
		r.Header.Set("Authorization", tc.owner)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		manualResult(f.t, rec, tc.status)
	}
}

func testManualCapacity(t *testing.T) {
	f := setupManual(t)
	var manual, imports atomic.Pointer[manualBarrier]
	tr := &manualTrace{onEnd: func(query string, pid uint32) {
		if strings.Contains(query, "pg_advisory_xact_lock") {
			manual.Load().hold(pid)
		}
		if b := imports.Load(); b != nil && strings.HasPrefix(query, "begin") {
			b.hold(pid)
		}
	}}
	cfg, store, db := f.manualPool(tr)
	h := cfg.router(store)
	before := f.state()
	// Repeat the full wave on the same router to detect any lost permit.
	for wave := range 2 {
		m, b := barrier(t), barrier(t)
		defer m.open()
		defer b.open()
		manual.Store(m)
		imports.Store(nil)
		calls := f.manualWave(h)
		ids := m.wait(5)
		f.observeSessions(ids)
		f.excessManual(h)
		require.Equal(t, before, f.state())
		resultIDs(t, postBatch(f.ctx, h, f.owner, "", batchJSON), 201)
		before = f.state()
		imports.Store(b)
		first, second := f.start(h, "", batchJSON, 10*time.Second), f.start(h, "", batchJSON, 10*time.Second)
		ids = append(ids, b.wait(2)...)
		f.observeSessions(ids)
		f.excessManual(h)
		ctx, cancel := context.WithTimeout(f.ctx, time.Second)
		resultIDs(t, postBatch(ctx, h, f.owner, "", batchJSON), 503)
		require.NoError(t, ctx.Err(), "excess import queued")
		cancel()
		f.readers(h)()
		f.observeSessions(ids)
		require.Equal(t, before, f.state())
		m.open()
		b.open()
		for _, call := range calls {
			manualResult(t, call.wait(t), 201)
		}
		for _, call := range []*batchCall{first, second} {
			require.Len(t, resultIDs(t, call.wait(t), 201), 2)
		}
		require.Len(t, f.events(), (wave+1)*5)
		require.Len(t, f.rows(), (wave+1)*11)
		require.Zero(t, db.Stats().InUse)
		before = f.state()
	}
}

// Hold only after the real event write has returned. The database/sql
// cancellation goroutine can then enter Rollback before the handler resumes.
type pauseAfterEvent struct {
	dao.DAO
	pause *manualBarrier
}
type pausedTx struct {
	dao.Tx
	pause *manualBarrier
}

func (p pauseAfterEvent) Begin(ctx context.Context) (dao.Tx, error) {
	tx, err := p.DAO.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return pausedTx{tx, p.pause}, nil
}
func (tx pausedTx) RecordManualPublication(ctx context.Context, id domain.AdID, owner domain.UserID, checked time.Time) error {
	err := tx.Tx.RecordManualPublication(ctx, id, owner, checked)
	if err == nil {
		tx.pause.hold(0)
	}
	return err
}

func testManualCleanup(t *testing.T) {
	f := setupManual(t)
	events, rollbacks, replacements := barrier(t), barrier(t), barrier(t)
	defer events.open()
	defer rollbacks.open()
	defer replacements.open()
	var replacing atomic.Pointer[manualBarrier]
	var commits atomic.Int32
	tr := &manualTrace{
		onStart: func(q string, pid uint32) {
			switch q {
			case "rollback":
				rollbacks.hold(pid)
			case "commit":
				commits.Add(1)
			}
		},
		onEnd: func(q string, pid uint32) {
			if b := replacing.Load(); b != nil && strings.HasPrefix(q, "begin") {
				b.hold(pid)
			}
		},
	}
	cfg, store, db := f.manualPool(tr)
	h := cfg.router(pauseAfterEvent{store, events})
	before := f.state()
	originals := f.manualWave(h)
	events.wait(5)
	for _, c := range originals {
		c.cancel()
	}
	ids := rollbacks.wait(5)
	f.observeSessions(ids)
	events.open()
	for _, c := range originals {
		require.EqualValues(t, 1, manualResult(t, c.wait(t), 503))
	}
	require.Equal(t, 5, db.Stats().InUse, "rollback still holds its connection")
	require.Equal(t, before, f.state())
	replacing.Store(replacements)
	next := f.manualWave(h)
	f.observeSessions(append(ids, replacements.wait(5)...))
	require.Equal(t, 10, db.Stats().InUse)
	f.excessManual(h)

	// Use a second router with free permits on the same exhausted pool.
	// Its deadline must expire in Begin, before any transaction can start.
	other := cfg.router(store)
	waits, seq := db.Stats().WaitCount, f.sequence()
	ctx, cancel := context.WithTimeout(f.ctx, 500*time.Millisecond)
	defer cancel()
	require.EqualValues(t, 1, manualResult(t, postManual(ctx, other, f.owner), 503))
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.Equal(t, waits+1, db.Stats().WaitCount)
	require.Equal(t, seq, f.sequence())
	require.Equal(t, before, f.state())

	start := db.Stats().WaitCount
	checkReads := f.readers(h)
	require.Eventually(t, func() bool { return db.Stats().WaitCount >= start+2 }, 2*time.Second, 5*time.Millisecond, "both reads must queue behind stalled cleanup")
	rollbacks.open()
	checkReads()
	for _, c := range next {
		c.cancel()
	}
	replacements.open()
	for _, c := range next {
		require.EqualValues(t, 1, manualResult(t, c.wait(t), 503))
	}
	require.Eventually(t, func() bool { return db.Stats().InUse == 0 }, 3*time.Second, 5*time.Millisecond)
	require.Zero(t, commits.Load())
	require.Equal(t, before, f.state())
	// All five permits must be available again before a new transaction can commit.
	recovered := barrier(t)
	defer recovered.open()
	replacing.Store(recovered)
	last := f.manualWave(h)
	f.observeSessions(recovered.wait(5))
	recovered.open()
	for _, c := range last {
		manualResult(t, c.wait(t), 201)
	}
	require.EqualValues(t, 5, commits.Load())
	require.Len(t, f.rows(), 5)
	require.Len(t, f.events(), 5)
	require.Zero(t, db.Stats().InUse)
}
