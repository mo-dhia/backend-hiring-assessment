package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	t      *testing.T
	ctx    context.Context
	db     *pgx.Conn
	router http.Handler
}

func setupImport(t *testing.T) *importFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	store, conn := newDeleteTestStore(t, ctx, deleteTestConfig(t))
	f := &importFixture{t, ctx, conn, Config{}.router(store)}
	f.exec("ALTER SEQUENCE ads_id_seq RESTART WITH 9007199254740993")
	return f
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

func (f *importFixture) snapshot() string {
	f.t.Helper()
	var data string
	require.NoError(f.t, f.db.QueryRow(f.ctx, `SELECT jsonb_agg(a ORDER BY id)::text FROM ads a`).Scan(&data))
	return data
}

func postBatch(ctx context.Context, h http.Handler, owner, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, "POST", "/ads/import", strings.NewReader(body))
	req.Header.Set("Authorization", owner)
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
	return resultIDs(f.t, postBatch(f.ctx, f.router, batchOwner, key, body), status)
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
		{ids[0], "bike", 9007199254740993, "photo", batchOwner},
		{ids[1], "desk", -1, "", batchOwner},
	}, f.rows())
}

func TestImportAdsPostgres(t *testing.T) {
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

	t.Run("unkeyed_commit_rejection", func(t *testing.T) {
		commitRejection(t, "", "ads")
	})

	t.Run("manual", func(t *testing.T) {
		f := setupImport(t)
		for _, owner := range []string{"invalid", batchOwner} {
			req := httptest.NewRequestWithContext(f.ctx, "POST", "/ads", strings.NewReader(`{"title":"one","price_cents":-9223372036854775808,"photo_url":"p"}`))
			req.Header.Set("Authorization", owner)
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
		{"cross_item_defaults", `{"ads":[{"title":"a","price_cents":5,"photo_url":"p"},{},null,{"title":null},{"price_cents":3},{"title":"b","price_cents":1,"photo_url":"q"}]}`, []persistedAd{{Title: "a", Price: 5, Photo: "p"}, {}, {}, {}, {Price: 3}, {Title: "b", Price: 1, Photo: "q"}}},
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
		})
	}
}

func commitRejection(t *testing.T, key, table string) {
	t.Helper()
	f := setupImport(t)
	// A sequence records that COMMIT reached the trigger even after rollback.
	f.exec(fmt.Sprintf(`CREATE SEQUENCE commit_seen;
 CREATE FUNCTION reject_commit() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  PERFORM nextval('commit_seen');
  RAISE EXCEPTION 'reject commit';
 END $$;
 CREATE CONSTRAINT TRIGGER refuse AFTER INSERT ON %s
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_commit()`, table))
	before := f.snapshot()
	f.submit(key, batchJSON, 500)
	var fired bool
	require.NoError(t, f.db.QueryRow(f.ctx, "SELECT is_called FROM commit_seen").Scan(&fired))
	require.True(t, fired)
	require.Equal(t, before, f.snapshot(), "failed commit published a prefix")
	f.exec("DROP TRIGGER refuse ON " + table)
	ids := f.submit(key, batchJSON, 201)
	f.checkBatch(ids)
}
