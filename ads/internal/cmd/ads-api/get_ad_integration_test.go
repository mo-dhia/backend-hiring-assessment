package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/postgres"
	adshttp "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/http"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

// TestGetAdByIDPostgres exercises the HTTP route through the real use case and SQL query.
// Set ADS_TEST_DATABASE_URL to a PostgreSQL database that permits temporary tables.
func TestGetAdByIDPostgres(t *testing.T) {
	dsn := os.Getenv("ADS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ADS_TEST_DATABASE_URL to run the PostgreSQL integration test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	schema, err := os.ReadFile("dao/postgres/migrations/001_create_tables.sql")
	require.NoError(t, err)

	// A lookup stuck on zero returns a plausible 200. A truncated 64-bit ID collides with 1.
	const fixtures = `INSERT INTO pg_temp.ads (id, title, price_cents, photo_url, user_id) VALUES
		(0, 'chair', 100, '', '00000000-0000-0000-0000-000000000001'),
		(1, 'sofa', 25000, '', '00000000-0000-0000-0000-000000000002'),
		(4294967297, 'bike', 5000, '', '00000000-0000-0000-0000-000000000003')`
	router := newLookupRouter(t, ctx, dsn, string(schema)+"\n"+fixtures)

	for _, tc := range []struct {
		path   string
		status int
		id     int64
		title  string
	}{
		{"/ads/1", http.StatusOK, 1, "sofa"},
		{"/ads/4294967297", http.StatusOK, 4294967297, "bike"},
		{"/ads/101", http.StatusNotFound, 0, ""},
		{"/ads/9223372036854775808", http.StatusBadRequest, 0, ""}, // One above the signed 64-bit maximum.
	} {
		t.Run("GET "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, tc.path, nil))
			require.Equal(t, tc.status, rec.Code)
			if tc.status == http.StatusOK {
				var ad struct {
					ID    int64  `json:"id"`
					Title string `json:"title"`
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ad))
				assert.Equal(t, tc.id, ad.ID)
				assert.Equal(t, tc.title, ad.Title)
			}
		})
	}

	t.Run("query failure returns 500", func(t *testing.T) {
		// A separate session without the ads table produces a real PostgreSQL error.
		router := newLookupRouter(t, ctx, dsn, "")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/ads/1", nil))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

// newLookupRouter gives each pooled connection its own temporary schema.
// Closing the pool removes all fixtures, even if a request failed.
func newLookupRouter(t *testing.T, ctx context.Context, dsn, setup string) http.Handler {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.AfterConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
		return conn.Exec(ctx, "SET search_path = pg_temp;\n"+setup).Close()
	}
	connStr := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(connStr) })

	store, err := postgres.New(ctx, connStr)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })

	return adshttp.NewRouter(adshttp.Usecases{GetAd: usecase.NewGetAdByIDFunc(store)})
}
