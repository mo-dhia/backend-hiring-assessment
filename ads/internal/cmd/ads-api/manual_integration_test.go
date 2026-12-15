package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const (
	manualBody = `{"title":"lamp","price_cents":9007199254740993,"photo_url":"photo"}`
	ownerLock  = `SELECT pg_advisory_xact_lock(hashtextextended('manual:' || $1::uuid::text,0))`
)

func TestManualQuotaPostgres(t *testing.T) {
	t.Run("rolling", testManualRolling)
	t.Run("imports", testManualImports)
	t.Run("failures", testManualFailures)
	t.Run("contention", testManualContention)
	t.Run("delayed_commit", testDelayedCommit)
	t.Run("fairness", testManualFairness)
	t.Run("capacity", testManualCapacity)
	t.Run("canceled_cleanup", testManualCleanup)
}

// Advisory locks span the database, including otherwise isolated test schemas.
func manualOwner() string {
	var b [16]byte
	rand.Read(b[:])
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (f *importFixture) alias() string {
	return "{" + strings.ToUpper(f.owner) + "}"
}

func setupManual(t *testing.T) *importFixture {
	t.Helper()
	f := setupImport(t)
	f.owner = manualOwner()
	data, err := os.ReadFile("dao/postgres/migrations/004_manual_publications.sql")
	require.NoError(t, err)
	f.exec(string(data))
	// Only in this isolated schema, simulate the end of the upgrade pause.
	f.exec("UPDATE manual_quota_start SET opens_at='epoch'")
	return f
}

func postManual(ctx context.Context, h http.Handler, owner string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, "POST", "/ads", strings.NewReader(manualBody))
	r.Header.Set("Authorization", owner)
	r.Header.Set("Idempotency-Key", "ignored")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func manualResult(t *testing.T, w *httptest.ResponseRecorder, want int) int64 {
	t.Helper()
	require.Equal(t, want, w.Code, "manual response %s", w.Body.String())
	if want != 201 {
		require.Empty(t, w.Body.Bytes())
	}
	if want == 429 || want == 503 {
		delay, err := strconv.ParseInt(w.Header().Get("Retry-After"), 10, 64)
		require.NoError(t, err)
		require.Positive(t, delay)
		require.Equal(t, []string{strconv.FormatInt(delay, 10)}, w.Header().Values("Retry-After"))
		return delay
	}
	require.Empty(t, w.Header().Values("Retry-After"))
	if want != 201 {
		return 0
	}
	var data struct{ ID int64 }
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &data))
	require.Equal(t, fmt.Sprintf("{\"id\":%d}\n", data.ID), w.Body.String())
	require.GreaterOrEqual(t, data.ID, firstGenerated)
	return data.ID
}

func (f *importFixture) publish(owner string) int64 {
	f.t.Helper()
	return manualResult(f.t, postManual(f.ctx, f.router, owner), 201)
}

func (f *importFixture) now() time.Time {
	var now time.Time
	require.NoError(f.t, f.db.QueryRow(f.ctx, "SELECT clock_timestamp()").Scan(&now))
	return now
}

func (f *importFixture) history() string {
	f.t.Helper()
	var snapshot string
	require.NoError(f.t, f.db.QueryRow(f.ctx, `SELECT jsonb_build_array(
		(SELECT jsonb_agg(p ORDER BY ad_id) FROM manual_publications p),
		(SELECT opens_at FROM manual_quota_start))::text`).Scan(&snapshot))
	return snapshot
}

func (f *importFixture) state() string { return f.snapshot() + f.history() }

func (f *importFixture) sequence() string {
	var v string
	require.NoError(f.t, f.db.QueryRow(f.ctx, "SELECT ROW(last_value,is_called)::text FROM ads_id_seq").Scan(&v))
	return v
}

type publication struct {
	ID    int64
	Owner string
	At    time.Time
}

func (f *importFixture) events() []publication {
	f.t.Helper()
	rows, err := f.db.Query(f.ctx, "SELECT ad_id,owner_id::text,published_at FROM manual_publications ORDER BY ad_id")
	require.NoError(f.t, err)
	events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[publication])
	require.NoError(f.t, err)
	return events
}

func (f *importFixture) checkPublished(id int64, owner string) publication {
	f.t.Helper()
	var ad persistedAd
	var event publication
	var created time.Time
	err := f.db.QueryRow(f.ctx, `SELECT id,title,price_cents,photo_url,user_id::text,created_at,ad_id,owner_id::text,published_at
	  FROM ads JOIN manual_publications ON ad_id=id WHERE id=$1`, id).Scan(
		&ad.ID, &ad.Title, &ad.Price, &ad.Photo, &ad.Owner, &created, &event.ID, &event.Owner, &event.At)
	require.NoError(f.t, err)
	require.Equal(f.t, persistedAd{id, "lamp", 9007199254740993, "photo", owner}, ad)
	require.Equal(f.t, id, event.ID)
	require.Equal(f.t, owner, event.Owner)
	require.False(f.t, event.At.Before(created) || event.At.After(f.now()))
	return event
}

// Bracket the decision with independent database timestamps, including
// the fractional second in which the Retry-After header rounds up.
func (f *importFixture) denied(owner string, code int, until time.Time) {
	f.t.Helper()
	before, seq := f.state(), f.sequence()
	start := f.now()
	delay := manualResult(f.t, postManual(f.ctx, f.router, owner), code)
	end := f.now()
	ceil := func(d time.Duration) int64 { return int64((d + time.Second - 1) / time.Second) }
	require.GreaterOrEqual(f.t, delay, ceil(until.Sub(end)))
	require.LessOrEqual(f.t, delay, ceil(until.Sub(start)))
	require.Equal(f.t, before, f.state())
	require.Equal(f.t, seq, f.sequence(), "denial consumed an ID")
}

func (f *importFixture) deleteOwned(id int64) {
	f.t.Helper()
	req := httptest.NewRequestWithContext(f.ctx, "DELETE", fmt.Sprintf("/ads/%d", id), nil)
	req.Header.Set("Authorization", f.owner)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	require.Equal(f.t, 204, w.Code)
}

func testManualRolling(t *testing.T) {
	f := setupManual(t)
	// A successful POST whose response never reaches the caller still counts.
	sent := make(chan *httptest.ResponseRecorder, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		sent <- w
		panic(http.ErrAbortHandler) // Drop the connection before sending even the status line.
	}))
	defer server.Close()
	r, err := http.NewRequestWithContext(f.ctx, "POST", server.URL+"/ads", strings.NewReader(manualBody))
	require.NoError(t, err)
	r.Header.Set("Authorization", f.owner)
	r.Header.Set("Idempotency-Key", "ignored")
	resp, err := server.Client().Do(r)
	if resp != nil {
		resp.Body.Close()
	}
	require.Nil(t, resp, "client received a response")
	require.ErrorIs(t, err, io.EOF)
	select {
	case w := <-sent:
		require.EqualValues(t, firstGenerated, manualResult(t, w, 201))
	case <-f.ctx.Done():
		t.Fatal("server never finished manual publication")
	}
	first := f.checkPublished(firstGenerated, f.owner)
	for i := 1; i < 5; i++ {
		id := f.publish(" " + f.alias() + " ")
		require.Equal(t, firstGenerated+int64(i), id)
		f.checkPublished(id, f.owner)
	}
	require.Len(t, f.rows(), 5)
	require.Len(t, f.events(), 5)
	f.countReceipts(0)
	f.router = Config{}.router(f.pool(f.db.Config().Copy()))
	f.denied(f.owner, 429, first.At.Add(24*time.Hour))
	history := f.history()
	f.deleteOwned(first.ID)
	require.Len(t, f.rows(), 4)
	require.Equal(t, history, f.history(), "delete refunded publication")
	f.denied(f.alias(), 429, first.At.Add(24*time.Hour))
	other := manualOwner()
	otherFirst := f.checkPublished(f.publish(other), other)
	f.exec("UPDATE manual_publications SET published_at=clock_timestamp()-interval '24 hours' WHERE ad_id=$1", first.ID)
	f.checkPublished(f.publish(f.owner), f.owner)
	require.Len(t, f.events(), 7)
	f.denied(f.owner, 429, f.events()[1].At.Add(24*time.Hour))
	// Even for a full owner, the global upgrade pause takes precedence.
	var opens time.Time
	require.NoError(t, f.db.QueryRow(f.ctx, "UPDATE manual_quota_start SET opens_at=clock_timestamp()+interval '2 hours' RETURNING opens_at").Scan(&opens))
	// The pause applies only to manual writes. Exercise imports and both
	// reads before and after replacing the application pool and router.
	paused := f.history()
	for i := range 2 {
		if i == 1 {
			f.router = Config{}.router(f.pool(f.db.Config().Copy()))
		}
		f.denied(f.alias(), 503, opens)
		f.denied(other, 503, opens)
		key := fmt.Sprintf("paused-%d", i)
		prior := f.rows()
		ids := f.submit(key, batchJSON, 201)
		require.Len(t, ids, 2)
		require.Equal(t, append(prior,
			persistedAd{ids[0], "bike", 9007199254740993, "photo", f.owner},
			persistedAd{ids[1], "desk", -1, "", f.owner}), f.rows())
		f.countReceipts(i + 1)
		f.replay(key, batchJSON, ids)
		for _, path := range []string{"/ads?user_id=" + f.owner, fmt.Sprintf("/ads/%d", ids[0])} {
			w := httptest.NewRecorder()
			f.router.ServeHTTP(w, httptest.NewRequestWithContext(f.ctx, "GET", path, nil))
			require.Equal(t, 200, w.Code)
			require.Contains(t, w.Body.String(), fmt.Sprintf(`"id":%d,`, ids[0]))
		}
		f.deleteOwned(ids[1])
		require.Equal(t, append(prior, persistedAd{ids[0], "bike", 9007199254740993, "photo", f.owner}), f.rows())
		require.Equal(t, paused, f.history(), "paused traffic changed publication history or opening time")
	}
	// Simulate the end of the pause on this router. Opening the gate
	// must preserve each owner's usage, even for posts before opens_at.
	f.exec("UPDATE manual_quota_start SET opens_at=clock_timestamp()-interval '1 microsecond'")
	f.denied(f.owner, 429, f.events()[1].At.Add(24*time.Hour))
	for range 4 {
		f.checkPublished(f.publish(other), other)
	}
	f.denied(other, 429, otherFirst.At.Add(24*time.Hour))
	fresh := manualOwner()
	firstNew := f.checkPublished(f.publish(fresh), fresh)
	for range 4 {
		f.checkPublished(f.publish(fresh), fresh)
	}
	f.denied(fresh, 429, firstNew.At.Add(24*time.Hour))
	f.countReceipts(2)

	f.exec("DELETE FROM manual_quota_start")
	before := f.state()
	manualResult(t, postManual(f.ctx, f.router, f.owner), 500)
	require.Equal(t, before, f.state())
}

func testManualImports(t *testing.T) {
	f := setupManual(t)
	other := manualOwner()
	// Existing ads without publication records must not charge either owner.
	f.exec(`INSERT INTO ads(title,price_cents,photo_url,user_id)
		VALUES ('existing', 1, '', $1), ('existing', 2, '', $2)`, f.owner, other)
	for _, key := range []string{"before", "after"} {
		history := f.history()
		tx := f.hold(ownerLock, f.owner)
		unkeyed := f.submit("", batchJSON, 201)
		ids := f.submit(key, batchJSON, 201)
		require.NotEqual(t, unkeyed, ids)
		f.replay(key, batchJSON, ids)
		require.NoError(t, tx.Rollback(f.ctx))
		before := f.snapshot()
		f.exec("ALTER TABLE ads ADD CONSTRAINT reject_desk CHECK(title<>'desk') NOT VALID")
		f.submit("", batchJSON, 500)
		f.submit("fail", batchJSON, 500)
		f.exec("ALTER TABLE ads DROP CONSTRAINT reject_desk")
		require.Equal(t, before, f.snapshot())
		require.Equal(t, history, f.history(), "import changed quota history")
		if key == "before" {
			for _, owner := range []string{f.owner, other} {
				for range 5 {
					f.checkPublished(f.publish(owner), owner)
				}
			}
			f.denied(other, 429, f.events()[5].At.Add(24*time.Hour))
		}
		f.denied(f.owner, 429, f.events()[0].At.Add(24*time.Hour))
	}
	f.countReceipts(2)
	f.exec("DROP TABLE manual_quota_start, manual_publications")
	before := f.snapshot()
	manualResult(t, postManual(f.ctx, f.router, f.owner), 500)

	// Cancel after PostgreSQL reports the missing table, before the use case
	// classifies it. Retrying after one second cannot repair a missing migration.
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	cfg := f.db.Config().Copy()
	cfg.Tracer = &manualTrace{onError: func(code string) {
		if code == "42P01" {
			cancel()
		}
	}}
	h := Config{}.router(f.pool(cfg))
	manualResult(t, postManual(ctx, h, f.owner), 500)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, before, f.snapshot())
	require.Len(t, f.submit("", batchJSON, 201), 2)
	ids := f.submit("missing", batchJSON, 201)
	f.replay("missing", batchJSON, ids)
	f.countReceipts(3)
}

func testManualFailures(t *testing.T) {
	f := setupManual(t)
	f.submit("unrelated", batchJSON, 201)
	for range 4 {
		f.publish(f.owner)
	}
	before := f.state()
	f.exec(`CREATE SEQUENCE failed_step;
	CREATE FUNCTION reject_write() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN PERFORM nextval('failed_step'); RAISE EXCEPTION 'reject publication'; END $$`)
	for i, trigger := range []string{
		"TRIGGER reject_ad BEFORE INSERT ON ads",
		"TRIGGER reject_event BEFORE INSERT ON manual_publications",
		"CONSTRAINT TRIGGER reject_event AFTER INSERT ON manual_publications DEFERRABLE INITIALLY DEFERRED",
	} {
		f.exec("CREATE " + trigger + " FOR EACH ROW EXECUTE FUNCTION reject_write()")
		manualResult(t, postManual(f.ctx, f.router, f.owner), 500)
		var calls int
		require.NoError(t, f.db.QueryRow(f.ctx, "SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM failed_step").Scan(&calls))
		require.Equal(t, i+1, calls, "failure did not reach %s", trigger)
		require.Equal(t, before, f.state(), "failure leaked data at %s", trigger)
		if i == 0 {
			f.exec("DROP TRIGGER reject_ad ON ads")
		} else {
			f.exec("DROP TRIGGER reject_event ON manual_publications")
		}
	}
	manualLostCommit(f)
}
