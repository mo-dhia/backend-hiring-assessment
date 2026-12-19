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
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportSharedDeadlinePostgres(t *testing.T) {
	f := setupImport(t)
	s := httptest.NewServer(f.router)
	defer s.Close()
	before := f.snapshot()
	tx := f.hold("LOCK TABLE ads IN SHARE MODE")
	c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer c.Close()
	start := time.Now()
	require.NoError(t, c.SetDeadline(start.Add(14*time.Second)))
	_, err = fmt.Fprintf(c, "POST /ads/import HTTP/1.1\r\nHost: localhost\r\nAuthorization: %s\r\nIdempotency-Key: slow\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n{", fixtureHeader(batchOwner), len(batchJSON))
	require.NoError(t, err)
	reader := bufio.NewReader(c)
	interim, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	require.Equal(t, 100, interim.StatusCode)
	require.NoError(t, interim.Body.Close())
	// Spend half the handler budget receiving the body, then block the SQL.
	time.Sleep(5 * time.Second)
	_, err = io.WriteString(c, batchJSON[1:])
	require.NoError(t, err)
	f.waiters(1)
	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err, "database wait exceeded remaining upload budget")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	elapsed := time.Since(start)
	require.Equal(t, 503, resp.StatusCode)
	require.Equal(t, "1", resp.Header.Get("Retry-After"))
	require.Empty(t, body)
	t.Logf("upload and blocked INSERT took %s", elapsed)
	require.Greater(t, elapsed, 9*time.Second)
	require.Less(t, elapsed, 12*time.Second)
	f.waiters(0)
	require.Equal(t, before, f.snapshot())
	ids := f.recoverWrites(f.router, tx, "slow")
	f.checkBatch(ids)
	f.checkReceipt("slow", ids)
	f.replay("slow", batchJSON, ids)
}

// commitProbe withholds the successful response from this test's pgx pool.
// Its watchdog closes the socket only if the driver fails to stop the read.
type commitProbe struct {
	waitForExpiry           bool
	expired                 bool
	session                 *pgx.Conn
	begin, commit, deadline time.Time
	armed                   atomic.Bool
	attempts                int
	failed                  bool
	watchdog                *time.Timer
	fired                   chan struct{}
	observed                chan readOutcome
}
type readOutcome struct {
	started, ended time.Time
	n              int
	err            error
}

func (p *commitProbe) TraceQueryStart(ctx context.Context, c *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	switch {
	case strings.HasPrefix(q.SQL, "begin"):
		p.begin, _ = ctx.Deadline()
	case q.SQL == "commit":
		p.session = c
		p.attempts++
		if p.attempts == 1 {
			p.commit, _ = ctx.Deadline()
			conn := c.PgConn().Conn()
			p.watchdog = time.AfterFunc(time.Until(p.deadline)+time.Second, func() {
				defer close(p.fired)
				_ = conn.Close()
			})
			p.armed.Store(true)
		}
	}
	return ctx
}
func (p *commitProbe) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryEndData) {
	if p.attempts > 0 && q.Err != nil {
		p.failed = true
		if p.waitForExpiry {
			// Synchronize cancellation before the use case classifies the result.
			select {
			case <-ctx.Done():
				p.expired = errors.Is(ctx.Err(), context.DeadlineExceeded)
			case <-time.After(time.Second):
			}
		}
	}
}

type hideCommit struct {
	io.Reader
	probe *commitProbe
}

func (s hideCommit) Read(b []byte) (int, error) {
	if !s.probe.armed.CompareAndSwap(true, false) {
		return s.Reader.Read(b)
	}
	// PostgreSQL CommandComplete("COMMIT") followed by ReadyForQuery(idle).
	expected := []byte("C\x00\x00\x00\x0bCOMMIT\x00Z\x00\x00\x00\x05I")
	frame := make([]byte, len(expected))
	if _, err := io.ReadFull(s.Reader, frame); err != nil {
		return 0, err
	}
	if !bytes.Equal(frame, expected) {
		return 0, errors.New("unexpected database response at commit")
	}
	start := time.Now()
	n, err := s.Reader.Read(b)
	s.probe.observed <- readOutcome{start, time.Now(), n, err}
	return n, err
}

func TestImportLostCommitPostgres(t *testing.T) {
	f := setupImport(t)
	seed := func() string {
		t.Helper()
		var rows string
		require.NoError(t, f.db.QueryRow(f.ctx, `SELECT jsonb_agg(a ORDER BY id)::text FROM ads a WHERE id < $1`, firstGenerated).Scan(&rows))
		return rows
	}
	before := seed()
	f.countReceipts(0)
	p := &commitProbe{fired: make(chan struct{}), observed: make(chan readOutcome, 1)}
	cfg := f.db.Config().Copy()
	cfg.Tracer = p
	cfg.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend { return pgproto3.NewFrontend(hideCommit{r, p}, w) }
	h, events := f.loggingRouter(cfg)
	defer func() { assert.Empty(t, events) }()
	ctx, cancel := context.WithTimeout(f.ctx, 1500*time.Millisecond)
	defer cancel()
	p.deadline, _ = ctx.Deadline()
	response := postBatch(ctx, h, batchOwner, "lost", batchJSON)
	p.verify(t, ctx)
	resultIDs(t, response, 500)
	require.Equal(t, before, seed(), "lost acknowledgement changed pre-existing ads")
	ids := []int64{firstGenerated, firstGenerated + 1}
	f.checkBatch(ids)
	f.checkReceipt("lost", ids)
	saved := f.snapshot()
	f.router = Config{}.router(fixtureIdentity, f.pool(f.db.Config().Copy()))
	f.replay("lost", batchJSON, ids)
	f.submit("lost", "{}", 409)
	require.Equal(t, saved, f.snapshot())
}

func (p *commitProbe) verify(t *testing.T, ctx context.Context) {
	t.Helper()
	require.NotNil(t, p.watchdog, "COMMIT was not attempted")
	if !p.watchdog.Stop() {
		select {
		case <-p.fired:
			t.Fatal("watchdog fired: driver failed to stop the blocked read")
		case <-time.After(time.Second):
			t.Fatal("watchdog did not finish")
		}
	}
	require.Equal(t, p.deadline, p.begin, "BEGIN lost caller deadline")
	require.Equal(t, p.deadline, p.commit, "COMMIT lost caller deadline")
	require.Equal(t, 1, p.attempts)
	require.True(t, p.failed)
	select {
	case r := <-p.observed:
		require.True(t, r.started.Before(p.deadline))
		require.False(t, r.ended.Before(p.deadline))
		require.Zero(t, r.n)
		require.ErrorIs(t, r.err, os.ErrDeadlineExceeded)
		t.Logf("withheld COMMIT success, pgx socket read ended %s after caller deadline", r.ended.Sub(p.deadline))
	case <-time.After(time.Second):
		t.Fatal("missing intercepted COMMIT success")
	}
	select {
	case <-ctx.Done():
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("parent deadline did not expire")
	}
}

func manualLostCommit(f *importFixture) {
	t := f.t
	// Omit only the expected new pair from the independent before/after comparison.
	var next int64
	require.NoError(t, f.db.QueryRow(f.ctx, "SELECT last_value+1 FROM ads_id_seq").Scan(&next))
	otherData := func() string {
		var data string
		require.NoError(t, f.db.QueryRow(f.ctx, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(a ORDER BY id) FROM ads a WHERE id<>$1),
			(SELECT jsonb_agg(p ORDER BY ad_id) FROM manual_publications p WHERE ad_id<>$1),
			(SELECT jsonb_agg(r ORDER BY key_hash) FROM import_receipts r),
			(SELECT opens_at FROM manual_quota_start))::text`, next).Scan(&data))
		return data
	}
	before := otherData()
	p := &commitProbe{waitForExpiry: true, fired: make(chan struct{}), observed: make(chan readOutcome, 1)}
	cfg := f.db.Config().Copy()
	cfg.Tracer = p
	cfg.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend { return pgproto3.NewFrontend(hideCommit{r, p}, w) }
	f.router = Config{}.router(fixtureIdentity, f.pool(cfg))
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	p.deadline, _ = ctx.Deadline()
	w := postManual(ctx, f.router, f.owner)
	p.verify(t, ctx)
	require.True(t, p.expired, "caller must expire before failed commit classification")
	manualResult(t, w, 500)
	select {
	case <-p.session.PgConn().CleanupDone():
	case <-time.After(4 * time.Second):
		t.Fatal("failed commit socket was not cleaned up")
	}
	require.True(t, p.session.IsClosed())
	require.Eventually(t, func() bool {
		var gone bool
		return f.db.QueryRow(f.ctx, "SELECT NOT EXISTS(SELECT FROM pg_stat_activity WHERE pid=$1)", p.session.PgConn().PID()).Scan(&gone) == nil && gone
	}, 3*time.Second, 10*time.Millisecond, "lost commit session still active")
	require.Equal(t, before, otherData(), "uncertain commit changed older data")
	f.checkPublished(next, f.owner)
	events := f.events()
	require.Len(t, events, 5)
	f.denied(f.alias(), 429, events[0].At.Add(24*time.Hour))
	require.Equal(t, 1, p.attempts)
}
