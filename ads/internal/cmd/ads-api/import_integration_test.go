package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/postgres"
)

const (
	batchOwner           = "aaaaaaaa-0000-0000-0000-000000000001"
	otherOwner           = "bbbbbbbb-0000-0000-0000-000000000002"
	batchJSON            = `{"ads":[{"title":"bike","price_cents":9007199254740993,"photo_url":"photo"},{"title":"desk","price_cents":-1}]}`
	firstGenerated int64 = 9007199254740993
)

type importFixture struct {
	owner    string
	migrated bool
	t        *testing.T
	ctx      context.Context
	db       *pgx.Conn
	router   http.Handler
}

func preMigration(t *testing.T) *importFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	store, conn := newDeleteTestStore(t, ctx, deleteTestConfig(t))
	f := &importFixture{owner: batchOwner, t: t, ctx: ctx, db: conn, router: Config{}.router(fixtureIdentity, store)}
	f.exec("ALTER SEQUENCE ads_id_seq RESTART WITH 9007199254740993")
	return f
}

func setupImport(t *testing.T) *importFixture {
	f := preMigration(t)
	f.exec(f.migration())
	f.migrated = true
	return f
}
func (f *importFixture) migration() string {
	data, err := os.ReadFile("dao/postgres/migrations/003_import_receipts.sql")
	require.NoError(f.t, err)
	return string(data)
}

func (f *importFixture) exec(q string, args ...any) {
	f.t.Helper()
	_, err := f.db.Exec(f.ctx, q, args...)
	require.NoError(f.t, err)
}

func (f *importFixture) pool(cfg *pgx.ConnConfig) *postgres.DAO {
	f.t.Helper()
	dsn := stdlib.RegisterConnConfig(cfg)
	f.t.Cleanup(func() { stdlib.UnregisterConnConfig(dsn) })
	db, err := postgres.New(f.ctx, dsn)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { assert.NoError(f.t, db.Close()) })
	return db
}

func (f *importFixture) adsSnapshot() string {
	f.t.Helper()
	var data string
	require.NoError(f.t, f.db.QueryRow(f.ctx, `SELECT jsonb_agg(a ORDER BY id)::text FROM ads a`).Scan(&data))
	return data
}

func (f *importFixture) snapshot() string {
	f.t.Helper()
	data := f.adsSnapshot()
	if f.migrated {
		var receipts string
		require.NoError(f.t, f.db.QueryRow(f.ctx, `SELECT coalesce(jsonb_agg(r ORDER BY owner_id,key_hash)::text,'[]') FROM import_receipts r`).Scan(&receipts))
		data += receipts
	}
	return data
}

func postBatch(ctx context.Context, h http.Handler, owner, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, "POST", "/ads/import", strings.NewReader(body))
	req.Header.Set("Authorization", fixtureHeader(owner))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func resultIDs(t *testing.T, w *httptest.ResponseRecorder, status int) []int64 {
	t.Helper()
	require.Equal(t, status, w.Code, w.Body.String())
	if status == 503 {
		require.Equal(t, []string{"1"}, w.Header().Values("Retry-After"))
	} else {
		require.Empty(t, w.Header().Values("Retry-After"))
	}
	if status != 201 {
		require.Empty(t, w.Body.Bytes())
		return nil
	}
	var response struct {
		IDs []int64 `json:"ids"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.NotNil(t, response.IDs)
	return response.IDs
}

func (f *importFixture) submit(key, body string, status int) []int64 {
	f.t.Helper()
	return resultIDs(f.t, postBatch(f.ctx, f.router, f.owner, key, body), status)
}

type persistedAd struct {
	ID           int64
	Title        string
	Price        int64
	Photo, Owner string
}

func (f *importFixture) rows() []persistedAd {
	f.t.Helper()
	rows, err := f.db.Query(f.ctx, `SELECT id,title,price_cents,photo_url,user_id::text FROM ads WHERE id>4294967297 ORDER BY id`)
	require.NoError(f.t, err)
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[persistedAd])
	require.NoError(f.t, err)
	return got
}

func (f *importFixture) checkBatch(ids []int64) {
	f.t.Helper()
	require.Len(f.t, ids, 2)
	require.GreaterOrEqual(f.t, ids[0], firstGenerated)
	require.Greater(f.t, ids[1], ids[0])
	require.Equal(f.t, []persistedAd{
		{ids[0], "bike", 9007199254740993, "photo", f.owner},
		{ids[1], "desk", -1, "", f.owner},
	}, f.rows())
}

func TestImportAdsPostgres(t *testing.T) {
	t.Run("maximum", testMaximumBatch)
	t.Run("empty_item", testEmptyItem)
	t.Run("unkeyed", func(t *testing.T) {
		f := setupImport(t)
		before := f.snapshot()
		for _, input := range []string{"null", "{}", `{"ads":null}`, `{"ads":[]}`} {
			require.Empty(t, f.submit("", input, 201))
		}
		for _, input := range []string{"[]", `{"ads":{}}`, `{"ads":[{},{"user_id":"other"}]}`, `{"ads":[{},{"price_cents":9223372036854775808}]}`} {
			f.submit("", input, 400)
		}
		resultIDs(t, postBatch(f.ctx, f.router, "bad", "", batchJSON), 400)
		require.Equal(t, before, f.snapshot())
		f.exec("ALTER TABLE ads ADD CONSTRAINT reject_second CHECK (title <> 'desk')")
		f.submit("", batchJSON, 500)
		require.Equal(t, before, f.snapshot(), "earlier ad must roll back")
		f.exec("ALTER TABLE ads DROP CONSTRAINT reject_second")
		ids := f.submit("", batchJSON, 201)
		f.checkBatch(ids)
		require.NotEqual(t, ids, f.submit("", batchJSON, 201))
		require.Len(t, f.rows(), 4)
	})

	t.Run("commit_rejection", func(t *testing.T) { commitRejection(t, "reject") })
	t.Run("unkeyed_commit_rejection", func(t *testing.T) {
		commitRejection(t, "")
	})

	t.Run("keyed", testKeyedImport)
	t.Run("missing_migration", testMissingMigration)
	t.Run("maintenance", testReceiptCleanup)
	t.Run("retry_window", testRetryWindow)
	t.Run("manual", func(t *testing.T) {
		f := setupManual(t)
		for _, owner := range []string{"invalid", f.owner} {
			req := httptest.NewRequestWithContext(f.ctx, "POST", "/ads", strings.NewReader(`{"title":"one","price_cents":-9223372036854775808,"photo_url":"p"}`))
			req.Header.Set("Authorization", fixtureHeader(owner))
			w := httptest.NewRecorder()
			f.router.ServeHTTP(w, req)
			if owner == "invalid" {
				require.Equal(t, 400, w.Code)
				require.Empty(t, f.rows())
				continue
			}
			require.Equal(t, 201, w.Code)
			require.Equal(t, []persistedAd{{firstGenerated, "one", -1 << 63, "p", owner}}, f.rows())
		}
	})
	for _, tc := range []struct {
		name, body string
		want       []persistedAd
	}{
		{"repeated_item_fields", `{"adſ":[{"title":"bike","Title":null},{"title":"a","Title":"b","price_cents":3,"Price_cents":null,"photo_url":"p","Photo_URL":null}]}`, []persistedAd{{Title: "bike"}, {Title: "b", Price: 3, Photo: "p"}}},
		{"cross_item_defaults", `{"ads":[{"title":"a","price_cents":5,"photo_url":"p"},{"price_cents":3},{"title":"b","price_cents":1,"photo_url":"q"}]}`, []persistedAd{{Title: "a", Price: 5, Photo: "p"}, {Price: 3}, {Title: "b", Price: 1, Photo: "q"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupImport(t)
			ids := f.submit("", tc.body, 201)
			require.Len(t, ids, len(tc.want))
			for i := range tc.want {
				tc.want[i].ID = firstGenerated + int64(i)
				tc.want[i].Owner = batchOwner
				require.Equal(t, tc.want[i].ID, ids[i])
			}
			require.Equal(t, tc.want, f.rows())
			first := f.snapshot()
			keyed := f.submit("normalized", tc.body, 201)
			require.Len(t, keyed, len(ids))
			require.NotEqual(t, first, f.snapshot())
			var explicit []map[string]any
			for _, v := range tc.want {
				explicit = append(explicit, map[string]any{"title": v.Title, "price_cents": v.Price, "photo_url": v.Photo})
			}
			payload, err := json.Marshal(map[string]any{"ads": explicit})
			require.NoError(t, err)
			rows := f.rows()
			require.Len(t, rows, len(tc.want)*2)
			for i := range keyed {
				want := tc.want[i]
				want.ID = keyed[i]
				require.Equal(t, want, rows[len(ids)+i])
			}
			f.replay("normalized", string(payload), keyed)
			saved := f.snapshot()
			changed := batchJSON
			if tc.name == "repeated_item_fields" {
				changed = strings.Replace(tc.body, `"Title":null`, `"Title":"desk"`, 1)
			}
			f.submit("normalized", changed, 409)
			require.Equal(t, saved, f.snapshot())
		})
	}
}

func commitRejection(t *testing.T, key string) {
	t.Helper()
	f := setupImport(t)
	table, event, condition := "ads", "INSERT", ""
	if key != "" {
		// The initial reservation is incomplete. Only reject COMMIT if the
		// application saved the result of this batch in the same transaction.
		table, event = "import_receipts", "UPDATE"
		condition = "WHEN (OLD.completed_at IS NULL AND NEW.completed_at IS NOT NULL AND NEW.ad_ids IS NOT NULL AND NEW.result_hash IS NOT NULL)"
	}
	// A sequence records that COMMIT reached the trigger even after rollback.
	f.exec(fmt.Sprintf(`CREATE SEQUENCE commit_seen;
 CREATE FUNCTION reject_commit() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  PERFORM nextval('commit_seen');
  RAISE EXCEPTION 'reject commit';
 END $$;
 CREATE CONSTRAINT TRIGGER refuse AFTER %s ON %s
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW %s EXECUTE FUNCTION reject_commit()`, event, table, condition))
	before := f.snapshot()
	f.submit(key, batchJSON, 500)
	var fired bool
	require.NoError(t, f.db.QueryRow(f.ctx, "SELECT is_called FROM commit_seen").Scan(&fired))
	require.True(t, fired, "deferred rejection did not run at COMMIT")
	require.Equal(t, before, f.snapshot(), "failed commit published a prefix")
	f.exec("DROP TRIGGER refuse ON " + table)
	ids := f.submit(key, batchJSON, 201)
	f.checkBatch(ids)
	if key != "" {
		f.checkReceipt(key, ids)
		f.replay(key, batchJSON, ids)
	}
}

// Inspect the committed receipt before sending any retry to the API.
func (f *importFixture) checkReceipt(key string, ids []int64) {
	f.t.Helper()
	f.countReceipts(1)
	var saved []int64
	require.NoError(f.t, f.db.QueryRow(f.ctx, `SELECT ad_ids FROM import_receipts
 WHERE owner_id=$1 AND key_hash=sha256($2::bytea)`, f.owner, []byte(key)).Scan(&saved))
	require.Equal(f.t, ids, saved, "stored receipt IDs must match the committed ads in order")
}

func (f *importFixture) replay(key, body string, ids []int64) {
	f.t.Helper()
	original := f.snapshot()
	require.Equal(f.t, ids, f.submit(key, body, 201))
	require.Equal(f.t, original, f.snapshot(), "replay must leave ads and receipts unchanged")
}

func (f *importFixture) countReceipts(want int) {
	f.t.Helper()
	var n, valid int
	require.NoError(f.t, f.db.QueryRow(f.ctx, `SELECT count(*),count(*) FILTER(WHERE result_hash=import_result_v1(owner_id,key_hash,request_hash,item_count,completed_at,ad_ids)) FROM import_receipts`).Scan(&n, &valid))
	require.Equal(f.t, want, n)
	require.Equal(f.t, n, valid)
}

func testMissingMigration(t *testing.T) {
	f := preMigration(t)
	before := f.snapshot()
	f.submit("pending", batchJSON, 500)
	require.Equal(t, before, f.snapshot())
	f.checkBatch(f.submit("", batchJSON, 201))
	saved := f.snapshot()
	f.exec(f.migration())
	require.Equal(t, saved, f.snapshot())
	f.migrated = true
	ids := f.submit("pending", batchJSON, 201)
	original := f.snapshot()
	_, err := f.db.Exec(f.ctx, f.migration())
	require.ErrorContains(t, err, "42P07")
	require.Equal(t, original, f.snapshot())
	f.replay("pending", batchJSON, ids)
}

func testKeyedImport(t *testing.T) {
	f := setupImport(t)
	before := f.snapshot()
	for _, bad := range []string{`{"ads":{}}`, "[]", `{"ads":[],"AdS":[]}`, `{"ads":[{},{"title":"\u0000"}]}`} {
		f.submit("batch", bad, 400)
	}
	resultIDs(t, postBatch(f.ctx, f.router, "bad", "batch", "null"), 400)
	require.Equal(t, before, f.snapshot())
	f.exec("ALTER TABLE ads ADD CONSTRAINT reject_desk CHECK(title <> 'desk')")
	f.submit("batch", batchJSON, 500)
	require.Equal(t, before, f.snapshot())
	f.exec("ALTER TABLE ads DROP CONSTRAINT reject_desk")
	ids := f.submit("batch", batchJSON, 201)
	f.checkBatch(ids)
	f.countReceipts(1)
	saved := f.snapshot()
	other := f.db.Config().Copy()
	other.RuntimeParams["timezone"] = "Asia/Tokyo"
	replay := postBatch(f.ctx, Config{}.router(fixtureIdentity, f.pool(other)), "{AAAAAAAA000000000000000000000001}", "batch", `{"ads":[{"price_cents":9007199254740993,"Title":"bike","photo_url":"photo"},{"title":"desk","price_cents":-1,"photo_url":""}]}`)
	require.Equal(t, ids, resultIDs(t, replay, 201))
	for _, changed := range []string{"null", `{"ads":[{}]}`, strings.Replace(batchJSON, "bike", "hike", 1), strings.Replace(batchJSON, "photo\"", "other\"", 1), strings.Replace(batchJSON, "993", "992", 1), `{"ads":[{"title":"desk","price_cents":-1},{"title":"bike","price_cents":9007199254740993,"photo_url":"photo"}]}`} {
		f.submit("batch", changed, 409)
	}
	require.Equal(t, saved, f.snapshot())
	empty := f.submit("empty", "null", 201)
	require.Empty(t, empty)
	f.replay("empty", `{"ads":[]}`, empty)
	f.submit("empty", batchJSON, 409)
	zero := f.submit("zero", `{"ads":[{"title":"free"}]}`, 201)
	require.Len(t, zero, 1)
	f.replay("zero", `{"ads":[{"title":"free","price_cents":0}]}`, zero)
	single := f.submit("duplicate", `{"ads":[{"title":"bike","Title":null}]}`, 201)
	require.Len(t, single, 1)
	rows := f.rows()
	require.Len(t, rows, 4)
	require.Equal(t, persistedAd{single[0], "bike", 0, "", batchOwner}, rows[3])
	f.countReceipts(4)
	singleState := f.snapshot()
	f.replay("duplicate", `{"ads":[{"title":"bike"}]}`, single)
	f.submit("duplicate", `{"ads":[{"title":"bike","Title":"desk"}]}`, 409)
	require.Equal(t, singleState, f.snapshot())
	require.NotEqual(t, ids, resultIDs(t, postBatch(f.ctx, f.router, otherOwner, "batch", batchJSON), 201))
	f.countReceipts(5)
	r := httptest.NewRequestWithContext(f.ctx, "DELETE", fmt.Sprintf("/ads/%d", ids[0]), nil)
	r.Header.Set("Authorization", fixtureHeader(batchOwner))
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	require.Equal(t, 204, w.Code)
	f.replay("batch", batchJSON, ids)
}

func testRetryWindow(t *testing.T) {
	f := setupImport(t)
	const key = "shipment.1"
	ids := f.submit(key, batchJSON, 201)
	f.checkBatch(ids)
	f.checkReceipt(key, ids)
	original := f.rows()
	allAds := f.adsSnapshot()
	cleanup, err := os.ReadFile("dao/postgres/expire_receipts.sql")
	require.NoError(t, err)

	// Age the one receipt with its checksum intact. One minute of margin
	// on either side exceeds the entire fixture timeout.
	maintain := func(age time.Duration, wantDeleted int64) {
		t.Helper()
		var seconds int64
		err := f.db.QueryRow(f.ctx, `UPDATE import_receipts SET
 completed_at = stamp,
 result_hash = import_result_v1(owner_id,key_hash,request_hash,item_count,stamp,ad_ids)
 FROM (SELECT statement_timestamp() - make_interval(mins => $1) AS stamp) AS fixture
 RETURNING extract(epoch FROM statement_timestamp() - completed_at)::bigint`, int(age/time.Minute)).Scan(&seconds)
		require.NoError(t, err)
		require.Equal(t, age, time.Duration(seconds)*time.Second)
		f.checkReceipt(key, ids)
		before := f.snapshot()
		tag, err := f.db.Exec(f.ctx, string(cleanup))
		require.NoError(t, err)
		require.Equal(t, wantDeleted, tag.RowsAffected(), "cleanup at %s", age)
		if wantDeleted == 0 {
			require.Equal(t, before, f.snapshot())
		} else {
			f.countReceipts(0)
			require.Equal(t, allAds, f.adsSnapshot(), "cleanup must preserve every ad")
		}
	}

	maintain(168*time.Hour-time.Minute, 0)
	f.router = Config{}.router(fixtureIdentity, f.pool(f.db.Config().Copy()))
	before := f.snapshot()
	f.replay(key, batchJSON, ids)
	f.submit(key, strings.Replace(batchJSON, "993", "992", 1), 409)
	require.Equal(t, before, f.snapshot())

	maintain(192*time.Hour-time.Minute, 0)
	maintain(192*time.Hour+time.Minute, 1)

	// Demonstrate the hazard of retrying after cleanup. Clients must
	// reconcile expired batches instead of resending them.
	again := f.submit(key, batchJSON, 201)
	require.Len(t, again, len(original))
	want := append([]persistedAd(nil), original...)
	for i, row := range original {
		require.NotContains(t, ids, again[i])
		row.ID = again[i]
		want = append(want, row)
	}
	require.Equal(t, want, f.rows())
	f.checkReceipt(key, again)
}

func testReceiptCleanup(t *testing.T) {
	f := setupImport(t)
	for _, key := range []string{"expired", "current", "buffer", "locked", "changed", "broken", "empty"} {
		body := batchJSON
		if key == "empty" {
			body = "{}"
		}
		f.submit(key, body, 201)
	}
	f.exec(`UPDATE import_receipts SET completed_at=now()-CASE key_hash
 WHEN sha256('current'::bytea) THEN interval '6 days'
 WHEN sha256('buffer'::bytea) THEN interval '180 hours'
 ELSE interval '9 days' END`)
	f.exec(`UPDATE import_receipts SET result_hash=import_result_v1(owner_id,key_hash,request_hash,item_count,completed_at,ad_ids)
 WHERE key_hash<>sha256('changed'::bytea)`)
	f.exec(`UPDATE import_receipts SET ad_ids='[1,9223372036854775808]' WHERE key_hash=sha256('broken'::bytea)`)
	f.exec(`INSERT INTO import_receipts(owner_id,key_hash,request_hash,item_count) VALUES($1,sha256('pending'::bytea),sha256('x'::bytea),0)`, batchOwner)
	tx := f.hold(`SELECT * FROM import_receipts WHERE key_hash=sha256('locked'::bytea) FOR UPDATE`)
	maintenance, err := os.ReadFile("dao/postgres/expire_receipts.sql")
	require.NoError(t, err)
	c, err := pgx.ConnectConfig(f.ctx, f.db.Config().Copy())
	require.NoError(t, err)
	defer c.Close(f.ctx)
	tag, err := c.Exec(f.ctx, string(maintenance))
	require.NoError(t, err)
	require.Equal(t, int64(2), tag.RowsAffected())

	// Keep the same row locked across runs. A full page must leave one
	// eligible receipt for the next maintenance call.
	tag, err = c.Exec(f.ctx, `WITH expired AS (
 SELECT owner_id, sha256(('old-' || n)::bytea) AS digest, request_hash,
        item_count, now()-interval '9 days' AS completed, ad_ids
 FROM import_receipts CROSS JOIN generate_series(1,501) AS n
 WHERE key_hash=sha256('current'::bytea)
)
INSERT INTO import_receipts(owner_id,key_hash,request_hash,item_count,completed_at,ad_ids,result_hash)
SELECT owner_id,digest,request_hash,item_count,completed,ad_ids,
       import_result_v1(owner_id,digest,request_hash,item_count,completed,ad_ids)
FROM expired`)
	require.NoError(t, err)
	require.Equal(t, int64(501), tag.RowsAffected())
	for _, want := range []int64{500, 1} {
		tag, err := c.Exec(f.ctx, string(maintenance))
		require.NoError(t, err)
		require.Equal(t, want, tag.RowsAffected())
	}
	require.NoError(t, tx.Rollback(f.ctx))
	for _, k := range []string{"expired", "empty", "current", "buffer", "locked", "changed", "broken", "pending"} {
		var present bool
		require.NoError(t, f.db.QueryRow(f.ctx, `SELECT EXISTS(SELECT FROM import_receipts WHERE key_hash=sha256($1::bytea))`, []byte(k)).Scan(&present))
		require.Equal(t, k != "expired" && k != "empty", present, k)
	}
	before := f.snapshot()
	for _, key := range []string{"changed", "broken", "pending"} {
		f.submit(key, batchJSON, 500)
	}
	require.Equal(t, before, f.snapshot())
}

type receiptLog chan string

func (l receiptLog) Write(data []byte) (int, error) {
	select {
	case l <- string(data):
	default:
	}
	return len(data), nil
}
func (f *importFixture) loggingRouter(cfg *pgx.ConnConfig) (http.Handler, receiptLog) {
	l := make(receiptLog, 4)
	return newRouter(fixtureIdentity, f.pool(cfg), nil, slog.New(slog.NewJSONHandler(l, nil))), l
}
func TestImportReceiptBindingPostgres(t *testing.T) {
	f := setupImport(t)
	var events receiptLog
	// A suppressed completion must roll back both the reservation and its ads.
	f.exec(`CREATE FUNCTION skip_completion() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN RETURN NULL; END $$;
        CREATE TRIGGER skip_completion BEFORE UPDATE ON import_receipts
        FOR EACH ROW EXECUTE FUNCTION skip_completion()`)
	before := f.snapshot()
	f.submit("a", batchJSON, 500)
	require.Equal(t, before, f.snapshot())
	f.exec("DROP TRIGGER skip_completion ON import_receipts")
	f.router, events = f.loggingRouter(f.db.Config().Copy())
	ids := f.submit("a", batchJSON, 201)
	sibling := f.submit("b", batchJSON, 201)
	other := resultIDs(t, postBatch(f.ctx, f.router, otherOwner, "a", batchJSON), 201)
	require.NotEqual(t, ids, sibling)
	require.NotEqual(t, ids, other)
	f.replay("b", batchJSON, sibling)
	require.Equal(t, other, resultIDs(t, postBatch(f.ctx, f.router, otherOwner, "a", batchJSON), 201))
	f.submit("a", "{}", 409)
	require.Empty(t, events)
	f.exec("CREATE TEMP TABLE pristine AS TABLE import_receipts")
	for _, change := range []string{
		"request_hash=set_byte(request_hash,0,get_byte(request_hash,0)#1)",
		"item_count=1",
		"completed_at=completed_at-interval '1 minute'",
		"ad_ids=jsonb_build_array(ad_ids->1,ad_ids->0)",
		"ad_ids=(SELECT ad_ids FROM pristine WHERE owner_id=$1 AND key_hash=sha256('b'::bytea))",
		// Copy the stored result, including its timestamp. The only
		// difference from the source must be the key or the owner.
		"(ad_ids,completed_at,result_hash)=(SELECT ad_ids,completed_at,result_hash FROM pristine WHERE owner_id=$1 AND key_hash=sha256('b'::bytea))",
		"(ad_ids,completed_at,result_hash)=(SELECT ad_ids,completed_at,result_hash FROM pristine WHERE owner_id<>$1 AND key_hash=sha256('a'::bytea))",
		"ad_ids=NULL,completed_at=NULL,result_hash=NULL",
	} {
		f.exec("UPDATE import_receipts SET "+change+" WHERE owner_id=$1 AND key_hash=sha256('a'::bytea)", batchOwner)
		damaged := f.snapshot()
		f.submit("a", batchJSON, 500)
		f.submit("a", "{}", 500)
		require.Equal(t, damaged, f.snapshot(), change)
		f.exec("TRUNCATE import_receipts; INSERT INTO import_receipts TABLE pristine")
		f.replay("a", batchJSON, ids)
		f.submit("a", "{}", 409)
	}
	select {
	case line := <-events:
		var fields map[string]string
		require.NoError(t, json.Unmarshal([]byte(line), &fields))
		delete(fields, "time")
		require.Equal(t, map[string]string{"level": "ERROR", "msg": "invalid import receipt"}, fields)
	case <-time.After(time.Second):
		t.Fatal("missing redacted receipt warning")
	}
	require.Empty(t, events)
}

func testMaximumBatch(t *testing.T) {
	f := setupImport(t)
	var items []string
	for i := range 500 {
		items = append(items, fmt.Sprintf(`{"title":"item %d","price_cents":%d,"photo_url":"photo %d"}`, 499-i, i, i))
	}
	body := `{"ads":[` + strings.Join(items, ",") + "]}"
	// A BEFORE trigger can suppress a row without raising a database error.
	f.exec(`CREATE FUNCTION skip_one() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN IF NEW.price_cents=250 THEN RETURN NULL; END IF; RETURN NEW; END $$;
        CREATE TRIGGER skip_one BEFORE INSERT ON ads FOR EACH ROW EXECUTE FUNCTION skip_one()`)
	before := f.snapshot()
	f.submit("full", body, 500)
	require.Equal(t, before, f.snapshot())
	f.exec("DROP TRIGGER skip_one ON ads")
	ids := f.submit("full", body, 201)
	require.Len(t, ids, 500)
	rows := f.rows()
	require.Len(t, rows, 500)
	stored := make(map[int64]persistedAd)
	for _, row := range rows {
		stored[row.ID] = row
	}
	for i, id := range ids {
		require.Equal(t, persistedAd{id, fmt.Sprintf("item %d", 499-i), int64(i), fmt.Sprintf("photo %d", i), f.owner}, stored[id])
	}
	f.replay("full", body, ids)
	f.countReceipts(1)
}

func testEmptyItem(t *testing.T) {
	f := setupImport(t)
	// A pre-validation receipt for {"ads":[null]} with key old-empty.
	f.exec(`INSERT INTO import_receipts(owner_id,key_hash,request_hash,item_count,ad_ids,completed_at,result_hash)
    VALUES($1,sha256('old-empty'::bytea),decode('ba845fdb0f4078a12c01fe294030798c54215a6a4e637e4d919d15f4bd5aea22','hex'),
    1,'[9007199254740993]','2026-12-15T21:54:58.844997+01:00',
    decode('cfb5994d2f0a2412d0249bcd5b5ef35ad9aadf544d3499e83aecd40ae95aaa7f','hex'))`, f.owner)
	before, seq := f.snapshot(), f.sequence()
	f.replay("old-empty", `{"ads":[{}]}`, []int64{firstGenerated})
	f.replay("old-empty", `{"ads":[null]}`, []int64{firstGenerated})
	f.submit("old-empty", batchJSON, 409)
	for _, key := range []string{"", "new"} {
		for _, item := range []string{`null`, `{}`, `{"title":"  ","price_cents":0}`} {
			f.submit(key, `{"ads":[{"title":"bike"},`+item+`]}`, 400)
		}
	}
	require.Equal(t, before, f.snapshot())
	require.Equal(t, seq, f.sequence())

	// Legacy replay still requires a current import grant for the same owner.
	issuer := newTestIssuer(t, f.owner)
	f.router = Config{}.router(tokenVerifier(issuer.client(t), slog.Default()), f.pool(f.db.Config().Copy()))
	verified := &authFixture{importFixture: f, issuer: issuer}
	verified.batch("manual", "old-empty", `{"ads":[null]}`, 403)
	require.Equal(t, before, f.snapshot())
	require.Equal(t, seq, f.sequence())
	require.Equal(t, []int64{firstGenerated}, verified.batch("importer", "old-empty", `{"ads":[{}]}`, 201))
	require.Equal(t, before, f.snapshot())
	require.Equal(t, seq, f.sequence())
}
