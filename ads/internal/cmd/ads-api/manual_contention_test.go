package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type manualTrace struct {
	onStart, onEnd func(string, uint32)
	onError        func(string)
	lockErrors     atomic.Int32
}

type manualQuery struct{}

func (tr *manualTrace) TraceQueryStart(ctx context.Context, c *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if tr.onStart != nil {
		tr.onStart(data.SQL, c.PgConn().PID())
	}
	return context.WithValue(ctx, manualQuery{}, data.SQL)
}

func (tr *manualTrace) TraceQueryEnd(ctx context.Context, c *pgx.Conn, data pgx.TraceQueryEndData) {
	var pgErr *pgconn.PgError
	if errors.As(data.Err, &pgErr) {
		if pgErr.Code == "55P03" {
			tr.lockErrors.Add(1)
		}
		if tr.onError != nil {
			tr.onError(pgErr.Code)
		}
	}
	if tr.onEnd != nil && data.Err == nil {
		tr.onEnd(ctx.Value(manualQuery{}).(string), c.PgConn().PID())
	}
}

func (f *importFixture) startManual(h http.Handler, owner string) *batchCall {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.ctx)
	call := &batchCall{cancel: cancel, done: make(chan struct{})}
	go func() { defer close(call.done); call.response = postManual(ctx, h, owner) }()
	f.t.Cleanup(func() { cancel(); call.wait(f.t) })
	return call
}

// Keep the observation deadline well inside the three-second server lock cap.
func (f *importFixture) blocked(n int) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		var blocked int
		return f.db.QueryRow(f.ctx, `SELECT count(*) FROM pg_locks WHERE NOT granted
			AND locktype='advisory' AND pg_backend_pid()=ANY(pg_blocking_pids(pid))`).Scan(&blocked) == nil && blocked == n
	}, 1500*time.Millisecond, 5*time.Millisecond, "expected %d manual advisory lock waits", n)
}

func testManualContention(t *testing.T) {
	f := setupManual(t)
	trace := &manualTrace{}
	defer func() { assert.Zero(t, trace.lockErrors.Load(), "unexpected server lock timeout") }()
	cfg := f.db.Config().Copy()
	cfg.Tracer = trace
	cfg.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	var routers []http.Handler
	for range 3 {
		routers = append(routers, Config{}.router(fixtureIdentity, f.pool(cfg.Copy())))
	}

	// A shorter lock timeout still takes precedence over the local cap.
	short := cfg.Copy()
	limit := &manualTrace{}
	short.Tracer = limit
	short.RuntimeParams["lock_timeout"] = "75ms"
	h := Config{}.router(fixtureIdentity, f.pool(short))
	before := f.state()
	tx := f.hold(ownerLock, f.owner)
	require.EqualValues(t, 1, manualResult(t, postManual(f.ctx, h, f.owner), 503))
	require.EqualValues(t, 1, limit.lockErrors.Load())
	require.Equal(t, before, f.state())
	canceled := f.startManual(routers[0], f.owner)
	f.blocked(1)
	canceled.cancel()
	require.EqualValues(t, 1, manualResult(t, canceled.wait(t), 503))
	require.NoError(t, tx.Rollback(f.ctx))
	f.blocked(0)
	require.Equal(t, before, f.state())
	f.checkPublished(manualResult(t, postManual(f.ctx, h, f.owner), 201), f.owner)
	for range 4 {
		f.publish(f.owner)
	}
	original := f.events()
	tx = f.hold(ownerLock, f.owner)
	// An independent owner must finish while our owner is locked.
	other := manualOwner()
	f.checkPublished(manualResult(t, postManual(f.ctx, routers[0], other), 201), other)
	prior := f.rows()
	start := time.Now()
	var calls []*batchCall
	for i, owner := range []string{f.owner, f.alias(), strings.ReplaceAll(f.owner, "-", "")} {
		calls = append(calls, f.startManual(routers[i], owner))
	}
	f.blocked(3)
	// The uncommitted update makes the event expire only after every
	// contender has started. A stale snapshot or stale clock still sees five.
	f.exec("UPDATE manual_publications SET published_at=clock_timestamp()-interval '24 hours' WHERE ad_id=$1", original[0].ID)
	mark := f.now()
	require.NoError(t, tx.Commit(f.ctx))
	require.Less(t, time.Since(start), 2*time.Second, "contention fixture exceeded lock budget")
	var winner int64
	for _, call := range calls {
		w := call.wait(t)
		if w.Code == 201 {
			require.Zero(t, winner, "sixth manual publication committed")
			winner = manualResult(t, w, 201)
		} else {
			delay := manualResult(t, w, 429)
			require.Positive(t, delay)
			require.LessOrEqual(t, delay, int64(86400))
		}
	}
	require.NotZero(t, winner, "no writer saw the newly available slot")
	event := f.checkPublished(winner, f.owner)
	var created time.Time
	require.NoError(t, f.db.QueryRow(f.ctx, "SELECT created_at FROM ads WHERE id=$1", winner).Scan(&created))
	require.True(t, created.Before(mark) && event.At.After(mark), "publication must be stamped after the wait")
	require.Equal(t, append(prior, persistedAd{winner, "lamp", 9007199254740993, "photo", f.owner}), f.rows())
	require.Len(t, f.events(), 7)
	f.countReceipts(0)
	f.denied(f.alias(), 429, original[1].At.Add(24*time.Hour))
}

func testDelayedCommit(t *testing.T) {
	f := setupManual(t)
	trace := &manualTrace{}
	defer func() { assert.Zero(t, trace.lockErrors.Load(), "delayed commit hit server lock cap") }()
	cfg := f.db.Config().Copy()
	cfg.Tracer = trace
	a, b := Config{}.router(fixtureIdentity, f.pool(cfg)), Config{}.router(fixtureIdentity, f.pool(cfg.Copy()))
	f.exec(`CREATE FUNCTION delay_commit() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN PERFORM pg_advisory_xact_lock(hashtext(TG_TABLE_SCHEMA), TG_RELID::int); RETURN NEW; END $$;
	CREATE CONSTRAINT TRIGGER delay_commit AFTER INSERT ON manual_publications
	DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION delay_commit()`)
	before := f.state()
	tx := f.hold(`SELECT pg_advisory_xact_lock(hashtext(current_schema()), 'manual_publications'::regclass::int)`)
	start := time.Now()
	first := f.startManual(a, f.owner)
	f.blocked(1)
	observed := f.now()
	require.Equal(t, before, f.state(), "uncommitted pair became visible")
	// This delay separates two rounded seconds. Observe each actual lock
	// independently, then release both requests well before lock_timeout.
	time.Sleep(1200 * time.Millisecond)
	second := f.startManual(b, f.alias())
	require.Eventually(t, func() bool {
		var waiting bool
		return f.db.QueryRow(f.ctx, `SELECT EXISTS (
		 SELECT FROM pg_locks leader JOIN pg_locks follower ON leader.pid=ANY(pg_blocking_pids(follower.pid))
		 WHERE NOT leader.granted AND NOT follower.granted AND pg_backend_pid()=ANY(pg_blocking_pids(leader.pid))
		 AND leader.locktype='advisory' AND follower.locktype='advisory')`).Scan(&waiting) == nil && waiting
	}, 500*time.Millisecond, 5*time.Millisecond, "follower did not wait behind committing owner")
	released := f.now()
	require.NoError(t, tx.Rollback(f.ctx))
	require.Less(t, time.Since(start), 2*time.Second, "deferred trigger fixture exceeded hold budget")
	id := manualResult(t, first.wait(t), 201)
	next := manualResult(t, second.wait(t), 201)
	stamp := f.checkPublished(id, f.owner).At
	require.True(t, stamp.Before(observed))
	require.True(t, f.checkPublished(next, f.owner).At.After(released))
	lag := released.Sub(stamp)
	require.Greater(t, lag, time.Second)
	for range 3 {
		f.publish(f.owner)
	}
	require.Len(t, f.events(), 5)
	f.denied(f.owner, 429, stamp.Add(24*time.Hour))
	// Pin the decision clock for this schema and a fresh pool only. Use
	// the real event-stamping clock and the same HTTP path on both sides
	// of expiry, without relying on a request completing in a microsecond.
	decision := f.now()
	f.exec(fmt.Sprintf(`CREATE FUNCTION statement_timestamp() RETURNS timestamptz
		LANGUAGE sql STABLE AS $$ SELECT timestamptz '%s' $$`, decision.UTC().Format(time.RFC3339Nano)))
	fixed := cfg.Copy()
	fixed.RuntimeParams["search_path"] += ", pg_catalog"
	h := Config{}.router(fixtureIdentity, f.pool(fixed))
	cutoff := decision.Add(-24 * time.Hour)
	f.exec("UPDATE manual_publications SET published_at=$1 WHERE ad_id=$2", cutoff.Add(time.Microsecond), id)
	prior, seq := f.state(), f.sequence()
	require.EqualValues(t, 1, manualResult(t, postManual(f.ctx, h, f.alias()), 429))
	require.Equal(t, prior, f.state())
	require.Equal(t, seq, f.sequence(), "last-second refusal consumed an ID")

	// Exactly 24 hours since the stamp is still less than a day since
	// committed visibility, by at least the observed delay.
	f.exec("UPDATE manual_publications SET published_at=$1 WHERE ad_id=$2", cutoff, id)
	aged := f.events()[0]
	require.Equal(t, id, aged.ID)
	require.Equal(t, 24*time.Hour, decision.Sub(aged.At))
	require.Less(t, decision.Sub(aged.At.Add(lag)), 24*time.Hour)
	f.checkPublished(manualResult(t, postManual(f.ctx, h, f.owner), 201), f.owner)
	require.Len(t, f.events(), 6)
	f.denied(f.alias(), 429, f.events()[1].At.Add(24*time.Hour))
}
