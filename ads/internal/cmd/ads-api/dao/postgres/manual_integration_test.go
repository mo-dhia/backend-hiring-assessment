package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

func TestManualQuotaStorePostgres(t *testing.T) {
	if os.Getenv("ADS_TEST_DATABASE_URL") == "" {
		t.Skip("set ADS_TEST_DATABASE_URL to run the PostgreSQL integration test")
	}
	t.Run("cutover", testQuotaCutover)
	t.Run("window", testQuotaWindow)
	t.Run("transaction", testQuotaTransaction)
	t.Run("lock_timeout", testQuotaLockTimeout)
	t.Run("retention", testQuotaRetention)
}

type quotaFixture struct {
	t     *testing.T
	ctx   context.Context
	ctl   *pgx.Conn
	store *DAO
	owner domain.UserID
}

func randomOwner() domain.UserID {
	var b [16]byte
	rand.Read(b[:])
	return domain.UserID(fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]))
}

func quotaSQL(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

const publicationSchema = "migrations/004_manual_publications.sql"

func newQuotaFixture(t *testing.T) *quotaFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	t.Cleanup(cancel)
	cfg, err := pgx.ParseConfig(os.Getenv("ADS_TEST_DATABASE_URL"))
	require.NoError(t, err)
	schema := pgx.Identifier{"manual_" + rand.Text()}.Sanitize()
	cfg.RuntimeParams["search_path"] = schema
	ctl, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ctl.Close(context.Background()) })
	_, err = ctl.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = ctl.Close(cleanup)
		drop, err := pgx.ConnectConfig(cleanup, cfg)
		require.NoError(t, err)
		defer drop.Close(cleanup)
		_, err = drop.Exec(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		assert.NoError(t, err)
	})
	f := &quotaFixture{t: t, ctx: ctx, ctl: ctl, owner: randomOwner()}
	for _, name := range []string{"001_create_tables", "002_seed_data", "003_import_receipts"} {
		f.exec(quotaSQL(t, "migrations/"+name+".sql"))
	}
	f.store = f.pool()
	return f
}

func (f *quotaFixture) pool() *DAO {
	cfg := f.ctl.Config().Copy()
	cfg.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	f.t.Cleanup(func() { assert.NoError(f.t, db.Close()) })
	return &DAO{db: db}
}

func (f *quotaFixture) exec(q string, args ...any) int64 {
	f.t.Helper()
	res, err := f.ctl.Exec(f.ctx, q, args...)
	require.NoError(f.t, err)
	return res.RowsAffected()
}

func (f *quotaFixture) now() time.Time {
	f.t.Helper()
	var now time.Time
	require.NoError(f.t, f.ctl.QueryRow(f.ctx, "SELECT clock_timestamp()").Scan(&now))
	return now
}

func (f *quotaFixture) snapshot(tables ...string) string {
	f.t.Helper()
	var out strings.Builder
	for _, table := range tables {
		var data string
		require.NoError(f.t, f.ctl.QueryRow(f.ctx, "SELECT coalesce(jsonb_agg(x ORDER BY to_jsonb(x))::text,'[]') FROM "+table+" x").Scan(&data))
		out.WriteString(data)
	}
	return out.String()
}

func (f *quotaFixture) begin() dao.Tx {
	f.t.Helper()
	tx, err := f.store.Begin(f.ctx)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func (f *quotaFixture) quota(owner domain.UserID) dao.ManualQuota {
	f.t.Helper()
	tx := f.begin()
	q, err := tx.CheckManualQuota(f.ctx, owner)
	require.NoError(f.t, err)
	require.NoError(f.t, tx.Rollback())
	return q
}

const pendingReceipt = `INSERT INTO import_receipts(owner_id,key_hash,request_hash,item_count)
    VALUES ($1,sha256('key'),sha256('request'),0)`

func testQuotaCutover(t *testing.T) {
	f := newQuotaFixture(t)
	migration := quotaSQL(t, publicationSchema)
	const add = `INSERT INTO ads(title,price_cents,photo_url,user_id)
        SELECT 'previous',1,'',$1 FROM generate_series(1,5);`
	for _, scenario := range []string{
		"fresh", "extra low", "extra high", "restarted", "old", "missing",
		"receipt", "published", "deleted", "recent",
	} {
		// Rehearse each direct install in the original schema, keeping the real sequence.
		switch scenario {
		case "extra low", "extra high":
			// Explicit IDs leave all seed rows and the sequence unchanged.
			id := 0
			if scenario == "extra high" {
				id = 101
			}
			f.exec(`INSERT INTO ads(id,title,price_cents,photo_url,user_id,created_at)
				SELECT $1,title,price_cents,photo_url,user_id,created_at FROM ads WHERE id=1`, id)
			var stockSequence bool
			require.NoError(t, f.ctl.QueryRow(f.ctx, "SELECT is_called AND last_value=100 FROM ads_id_seq").Scan(&stockSequence))
			require.True(t, stockSequence)
		case "restarted":
			f.exec("ALTER SEQUENCE ads_id_seq RESTART WITH 100")
		case "old":
			f.exec("UPDATE ads SET created_at='2023-12-31 23:59:59+00' WHERE id=1")
		case "missing":
			f.exec("DELETE FROM ads WHERE id=1")
		case "receipt":
			f.exec(pendingReceipt, string(f.owner))
		case "published":
			f.exec(add, string(f.owner))
		case "deleted":
			require.EqualValues(t, 5, f.exec("DELETE FROM ads WHERE id>100"))
		case "recent":
			// Same IDs and sequence as a stock bootstrap, but a different history.
			f.exec("TRUNCATE ads RESTART IDENTITY")
			require.EqualValues(t, 100, f.exec(`INSERT INTO ads(title,price_cents,photo_url,user_id)
				SELECT 'recent',1,'',$1 FROM generate_series(1,100)`, string(f.owner)))
		}
		baseline := func() string {
			return f.snapshot("ads", "(SELECT last_value, is_called FROM ads_id_seq)", "import_receipts")
		}
		before := baseline()
		start := f.now()
		f.exec(migration)
		end := f.now()
		var opens time.Time
		require.NoError(t, f.ctl.QueryRow(f.ctx, "SELECT opens_at FROM manual_quota_start WHERE singleton").Scan(&opens))
		q := f.quota(f.owner)
		if scenario == "fresh" {
			require.Zero(t, q.PauseSeconds)
		} else {
			start = start.Add(24 * time.Hour)
			end = end.Add(24 * time.Hour)
			require.Positive(t, q.PauseSeconds, "missing cutover delay for %s", scenario)
		}
		require.False(t, opens.Before(start) || opens.After(end), "%s opens at %s outside [%s,%s]", scenario, opens, start, end)
		require.Zero(t, q.RetrySeconds)
		if scenario != "fresh" {
			if scenario == "published" {
				// The global pause and per-owner quota are independent decisions.
				f.exec(`INSERT INTO manual_publications SELECT id,user_id,clock_timestamp()
					FROM ads WHERE id>100`)
				both := f.quota(f.owner)
				require.Positive(t, both.PauseSeconds)
				require.Positive(t, both.RetrySeconds)
			}
			history := f.snapshot("manual_publications", "manual_quota_start")
			id, err := f.publish(f.ctx)
			require.ErrorContains(t, err, "denied")
			require.Zero(t, id)
			require.Equal(t, history, f.snapshot("manual_publications", "manual_quota_start"))
		}
		require.Equal(t, before, baseline())
		f.exec("DROP TABLE manual_publications, manual_quota_start")
		switch scenario {
		case "extra low", "extra high":
			require.EqualValues(t, 1, f.exec("DELETE FROM ads WHERE id IN (0,101)"))
		case "restarted":
			f.exec("SELECT setval('ads_id_seq',100,true)")
		case "old", "missing":
			f.exec("TRUNCATE ads RESTART IDENTITY")
			f.exec(quotaSQL(t, "migrations/002_seed_data.sql"))
		case "receipt":
			f.exec("DELETE FROM import_receipts")
		}
	}
}

func testQuotaWindow(t *testing.T) {
	f := newQuotaFixture(t)
	f.exec(quotaSQL(t, publicationSchema))
	owner := string(f.owner)
	// The same statement clock supplies both fixtures and the production comparison.
	const input = `WITH manual_quota_start AS (
        SELECT true AS singleton, statement_timestamp()+$6::interval AS opens_at
    ), manual_publications AS (
        SELECT $1::uuid AS owner_id, statement_timestamp()-interval '24 hours'+$4::interval AS published_at
        FROM generate_series(1,$5::integer)
    ) `
	query := func(n int, left, opening string) dao.ManualQuota {
		t.Helper()
		var q dao.ManualQuota
		err := f.ctl.QueryRow(f.ctx, input+manualQuota, owner, 24, 4, left, n, opening).
			Scan(&q.CheckedAt, &q.PauseSeconds, &q.RetrySeconds)
		require.NoError(t, err)
		return q
	}
	// The upgrade pause must not end early even when this owner has no events.
	for _, tc := range []struct {
		untilOpen string
		want      int64
	}{
		{"-1 microsecond", 0}, {"0", 0}, {"1 microsecond", 1}, {"1 second", 1}, {"70.01 seconds", 71},
	} {
		q := query(0, "0", tc.untilOpen)
		require.Equal(t, tc.want, q.PauseSeconds, "upgrade pause with %s left", tc.untilOpen)
		require.Zero(t, q.RetrySeconds)
	}
	for _, tc := range []struct {
		n    int
		left string
		want int64
	}{
		{0, "1 hour", 0}, {4, "1 hour", 0}, {5, "-1 microsecond", 0}, {5, "0", 0},
		{5, "1 microsecond", 1}, {5, "1 second", 1}, {5, "70 seconds", 70},
		{5, "70.01 seconds", 71}, {5, "25 hours", 90000},
	} {
		q := query(tc.n, tc.left, "0")
		require.Zero(t, q.PauseSeconds, "pause should end at equality")
		require.Equal(t, tc.want, q.RetrySeconds, "quota boundary with %d events and %s left", tc.n, tc.left)
	}
	// Cross the spring DST change in Europe/Paris. One calendar day is only 23 hours.
	f.exec(`SET TIME ZONE 'Europe/Paris'`)
	f.exec("SET search_path TO " + f.ctl.Config().RuntimeParams["search_path"] + ", pg_catalog")
	f.exec(`CREATE FUNCTION statement_timestamp() RETURNS timestamptz LANGUAGE sql STABLE
      AS $$ SELECT timestamptz '2026-03-29 12:00:00+02' $$`)
	f.exec("UPDATE manual_quota_start SET opens_at=statement_timestamp()")
	f.exec(`INSERT INTO manual_publications
       SELECT n,$1,statement_timestamp()-make_interval(hours=>n) FROM generate_series(1,6) n`, owner)
	f.exec(`UPDATE manual_publications SET published_at=statement_timestamp()-interval '23 hours 30 minutes' WHERE ad_id>=5`)
	// The stored query must choose the fifth newest, ignoring a sixth older stamp.
	f.exec(`UPDATE manual_publications SET published_at=published_at-interval '10 minutes' WHERE ad_id=6`)
	_, err := f.store.db.ExecContext(f.ctx, "SET TIME ZONE 'Europe/Paris'; SET search_path TO "+f.ctl.Config().RuntimeParams["search_path"]+", pg_catalog")
	require.NoError(t, err)
	alias := domain.UserID("{" + strings.ToUpper(owner) + "}")
	require.EqualValues(t, 1800, f.quota(alias).RetrySeconds, "fifth newest across DST")
	require.Zero(t, f.quota(randomOwner()).RetrySeconds)
	f.exec("DELETE FROM manual_quota_start")
	tx := f.begin()
	_, err = tx.CheckManualQuota(f.ctx, f.owner)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// Exercise the transaction methods in their required order without an HTTP dependency.
func (f *quotaFixture) publish(ctx context.Context) (domain.AdID, error) {
	tx, err := f.store.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	q, err := tx.CheckManualQuota(ctx, f.owner)
	if err != nil {
		return 0, err
	}
	if q.PauseSeconds != 0 || q.RetrySeconds != 0 {
		return 0, fmt.Errorf("denied: %+v", q)
	}
	id, err := tx.CreateAd(ctx, dao.CreateAdRequest{Title: "new", PriceCents: 42, OwnerID: f.owner})
	if err != nil {
		return 0, err
	}
	if err = tx.RecordManualPublication(ctx, id, f.owner, q.CheckedAt); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (f *quotaFixture) hold(query string, args ...any) pgx.Tx {
	f.t.Helper()
	tx, err := f.ctl.Begin(f.ctx)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = tx.Rollback(f.ctx) })
	_, err = tx.Exec(f.ctx, query, args...)
	require.NoError(f.t, err)
	return tx
}

func (f *quotaFixture) publishAfterWait(blocker pgx.Tx, expected string, onWait func()) domain.AdID {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 6*time.Second)
	defer cancel()
	type outcome struct {
		id  domain.AdID
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		id, err := f.publish(ctx)
		done <- outcome{id, err}
		close(done)
	}()
	defer func() {
		_ = blocker.Rollback(f.ctx)
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			f.t.Error("writer did not join")
		}
	}()
	wait, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer stop()
	for {
		select {
		case early := <-done:
			f.t.Fatalf("writer finished before %s wait: id=%d err=%v", expected, early.id, early.err)
		default:
		}
		_, err := blocker.Exec(wait, "SELECT pg_stat_clear_snapshot()")
		require.NoError(f.t, err, "missing %s wait", expected)
		var query string
		err = blocker.QueryRow(wait, `SELECT query FROM pg_stat_activity WHERE pg_backend_pid()=ANY(pg_blocking_pids(pid))`).Scan(&query)
		if err == nil && strings.Contains(query, expected) {
			break
		}
		if err != nil && err != pgx.ErrNoRows {
			require.NoError(f.t, err, "missing %s wait", expected)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if onWait != nil {
		onWait()
	}
	watermark := f.now()
	require.NoError(f.t, blocker.Commit(f.ctx))
	var result outcome
	select {
	case result = <-done:
	case <-time.After(4 * time.Second):
		f.t.Fatal("publication did not finish")
	}
	require.NoError(f.t, result.err, "publication after %s wait", expected)
	var created, published time.Time
	require.NoError(f.t, f.ctl.QueryRow(f.ctx, `SELECT a.created_at,p.published_at FROM ads a
        JOIN manual_publications p ON a.id=p.ad_id AND a.user_id=p.owner_id
        WHERE a.id=$1 AND a.user_id=$2 AND a.title='new' AND a.price_cents=42`, int64(result.id), string(f.owner)).Scan(&created, &published))
	require.True(f.t, created.Before(watermark))
	require.False(f.t, published.Before(watermark) || published.After(f.now()), "publication time predates %s release or is in future", expected)
	return result.id
}

func testQuotaTransaction(t *testing.T) {
	f := newQuotaFixture(t)
	f.exec(quotaSQL(t, publicationSchema))
	_, err := f.store.CheckManualQuota(f.ctx, f.owner)
	require.Error(t, err)
	require.Error(t, f.store.RecordManualPublication(f.ctx, 1, f.owner, f.now()))
	tx := f.begin()
	_, err = tx.CheckManualQuota(f.ctx, "bad owner")
	require.Error(t, err)
	require.ErrorIs(t, tx.RecordManualPublication(f.ctx, 1, f.owner, time.Time{}), dao.ErrPublicationClock)
	// The rejected arguments must leave the transaction usable.
	_, err = tx.CheckManualQuota(f.ctx, f.owner)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	owner := string(f.owner)
	f.exec(`INSERT INTO manual_publications SELECT -n,$1,clock_timestamp() FROM generate_series(1,5) n`, owner)
	// The fifth slot expires during the wait. The blocker commits its change.
	blocker := f.holdOwnerLock(owner)
	// A different spelling of the same UUID must wait on the canonical key.
	f.owner = domain.UserID("{" + strings.ToUpper(owner) + "}")
	id := f.publishAfterWait(blocker, "pg_advisory_xact_lock", func() {
		f.exec(`UPDATE manual_publications SET published_at=clock_timestamp()-interval '24 hours' WHERE ad_id=-5`)
	})
	require.EqualValues(t, 101, id)
	require.Positive(t, f.quota(f.owner).RetrySeconds)
	f.owner = randomOwner()
	f.publishAfterWait(f.hold("LOCK TABLE ads IN SHARE MODE"), "INSERT INTO ads", nil)

	state := func() string {
		return f.snapshot("ads", "manual_publications", "manual_quota_start", "import_receipts")
	}
	before := state()
	f.exec("ALTER TABLE ads ADD CONSTRAINT block_ad CHECK (title <> 'new') NOT VALID")
	_, err = f.publish(f.ctx)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, before, state())
	f.exec("ALTER TABLE ads DROP CONSTRAINT block_ad")

	// Only this test schema's event clock regresses after inserting the ad.
	// The five old events would all become active again at the new stamp.
	f.owner = randomOwner()
	f.exec(`INSERT INTO manual_publications SELECT -100-n,$1,clock_timestamp()-interval '24 hours 30 minutes'
        FROM generate_series(1,5) n`, string(f.owner))
	f.exec(pendingReceipt, string(f.owner))
	before = state()
	var previous int64
	require.NoError(t, f.ctl.QueryRow(f.ctx, "SELECT last_value FROM ads_id_seq").Scan(&previous))
	f.exec(fmt.Sprintf(`CREATE FUNCTION clock_timestamp() RETURNS timestamptz LANGUAGE sql VOLATILE AS $$
        SELECT pg_catalog.clock_timestamp() - CASE WHEN EXISTS(SELECT FROM ads WHERE id > %d)
        THEN interval '1 hour' ELSE interval '0' END $$`, previous))
	f.store = f.pool()
	_, err = f.store.db.ExecContext(f.ctx, "SET search_path TO "+f.ctl.Config().RuntimeParams["search_path"]+", pg_catalog")
	require.NoError(t, err)
	var active, shifted int
	require.NoError(t, f.ctl.QueryRow(f.ctx, `SELECT count(*) FILTER (WHERE published_at > now()-interval '24 hours'),
       count(*) FILTER (WHERE published_at > now()-interval '25 hours') FROM manual_publications WHERE owner_id=$1`, string(f.owner)).Scan(&active, &shifted))
	require.Zero(t, active)
	require.Equal(t, 5, shifted)
	id, err = f.publish(f.ctx)
	if err == nil {
		var count int
		require.NoError(t, f.ctl.QueryRow(f.ctx, `SELECT count(*) FROM manual_publications
		    WHERE owner_id=$1 AND published_at > (SELECT published_at - interval '24 hours'
		    FROM manual_publications WHERE ad_id=$2)`, string(f.owner), int64(id)).Scan(&count))
		t.Fatalf("backward clock admitted a publication with %d active events", count)
	}
	require.ErrorIs(t, err, dao.ErrPublicationClock)
	require.Zero(t, id)
	var last int64
	require.NoError(t, f.ctl.QueryRow(f.ctx, "SELECT last_value FROM ads_id_seq").Scan(&last))
	require.Equal(t, previous+1, last, "did not reach ad insert")
	require.Equal(t, before, state())
	f.exec("DROP FUNCTION " + f.ctl.Config().RuntimeParams["search_path"] + ".clock_timestamp()")
	_, err = f.publish(f.ctx)
	require.NoError(t, err)
	require.Zero(t, f.store.db.Stats().InUse)
}

// Use a separate control session with the canonical key, independent of the adapter SQL.
func (f *quotaFixture) holdOwnerLock(owner string) pgx.Tx {
	return f.hold(`SELECT pg_advisory_xact_lock(hashtextextended('manual:' || $1::uuid::text,0))`, owner)
}

func testQuotaLockTimeout(t *testing.T) {
	f := newQuotaFixture(t)
	f.exec(quotaSQL(t, publicationSchema))
	f.exec(`CREATE TABLE observed(pid int, timeout text, isolation text);
        CREATE FUNCTION observe() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN
            INSERT INTO observed VALUES(pg_backend_pid(),current_setting('lock_timeout'),current_setting('transaction_isolation'));
            RETURN NEW;
        END $$;
        CREATE TRIGGER observe_insert BEFORE INSERT ON manual_publications FOR EACH ROW EXECUTE FUNCTION observe()`)
	setting := func() (int, string) {
		var pid int
		var value string
		require.NoError(t, f.store.db.QueryRowContext(f.ctx, "SELECT pg_backend_pid(),current_setting('lock_timeout')").Scan(&pid, &value))
		return pid, value
	}
	for _, tc := range []struct {
		session, inside string
		min, max        time.Duration
	}{
		{"0", "3s", 2500 * time.Millisecond, 6 * time.Second},
		{"350ms", "350ms", 200 * time.Millisecond, 2 * time.Second},
		{"10s", "3s", 0, 0},
	} {
		if tc.session != "0" {
			_, err := f.store.db.ExecContext(f.ctx, "SET lock_timeout='"+tc.session+"'")
			require.NoError(t, err)
		}
		pid, initial := setting()
		require.Equal(t, tc.session, initial)
		f.owner = randomOwner()
		if tc.max != 0 {
			before := f.snapshot("ads", "manual_publications")
			blocker := f.holdOwnerLock(string(f.owner))
			ctx, cancel := context.WithTimeout(f.ctx, 7*time.Second)
			start := time.Now()
			id, err := f.publish(ctx)
			elapsed := time.Since(start)
			cancel()
			require.NoError(t, blocker.Rollback(f.ctx))
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr, "expected PostgreSQL lock timeout under %s", tc.session)
			require.Equal(t, "55P03", pgErr.Code)
			require.Zero(t, id)
			require.GreaterOrEqual(t, elapsed, tc.min)
			require.Less(t, elapsed, tc.max)
			require.Equal(t, before, f.snapshot("ads", "manual_publications"))
		}
		_, err := f.publish(f.ctx)
		require.NoError(t, err)
		var during int
		var timeout, isolation string
		require.NoError(t, f.ctl.QueryRow(f.ctx, "DELETE FROM observed RETURNING pid,timeout,isolation").Scan(&during, &timeout, &isolation))
		require.Equal(t, tc.inside, timeout)
		require.Equal(t, "read committed", isolation)
		after, value := setting()
		require.Equal(t, pid, during)
		require.Equal(t, pid, after)
		require.Equal(t, tc.session, value)
	}
}

func testQuotaRetention(t *testing.T) {
	f := newQuotaFixture(t)
	f.exec(quotaSQL(t, publicationSchema))
	f.exec(pendingReceipt, string(f.owner))
	f.exec("SET search_path TO " + f.ctl.Config().RuntimeParams["search_path"] + ", pg_catalog")
	// Freeze the statement clock in this schema for an exact 48-hour boundary.
	f.exec(`CREATE FUNCTION statement_timestamp() RETURNS timestamptz LANGUAGE sql STABLE
        AS $$ SELECT timestamptz '2026-03-30 12:00:00+02' $$`)
	f.exec(`INSERT INTO manual_publications SELECT n,$1,statement_timestamp() - n * interval '1 hour'
        FROM unnest(ARRAY[1,25,47,48,72]) AS n`, string(f.owner))
	tables := []string{"ads", "manual_quota_start", "import_receipts", "manual_publications"}
	before := f.snapshot(tables...)
	// The last ID is the oldest. The others tie, so ad_id breaks the tie.
	f.exec(`INSERT INTO manual_publications SELECT 100+n,$1,
		statement_timestamp()-CASE WHEN n=501 THEN interval '50 hours' ELSE interval '49 hours' END
        FROM generate_series(1,501) n`, string(f.owner))
	tx := f.begin()
	_, err := tx.(*DAO).tx.ExecContext(f.ctx, "SELECT FROM manual_publications WHERE ad_id=72 FOR UPDATE")
	require.NoError(t, err)
	cleanup := quotaSQL(t, "expire_manual_publications.sql")
	require.EqualValues(t, 500, f.exec(cleanup), "cleanup batch limit")
	var remaining int64
	require.NoError(t, f.ctl.QueryRow(f.ctx, "SELECT ad_id FROM manual_publications WHERE ad_id > 100").Scan(&remaining))
	require.EqualValues(t, 600, remaining, "cleanup must select the oldest events, then the lowest IDs")
	require.EqualValues(t, 1, f.exec(cleanup), "eligible events after first cleanup")
	require.EqualValues(t, 0, f.exec(cleanup), "protected retention window")
	require.Equal(t, before, f.snapshot(tables...))
	require.NoError(t, tx.Rollback())
	require.EqualValues(t, 1, f.exec(cleanup))
}
