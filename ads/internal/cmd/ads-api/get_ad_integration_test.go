package main

import (
	"context"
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
	const fixtures = `INSERT INTO pg_temp.ads (id, title, price_cents, photo_url, user_id, created_at) VALUES
		(0, 'chair', 100, '', '00000000-0000-0000-0000-000000000001', now()),
		(1, 'sofa', 25000, 'https://example.com/sofa.jpg', '00000000-0000-0000-0000-000000000002', '2024-05-01 11:00:00+02'),
		(4294967297, 'bike', 5000, 'https://example.com/bike.jpg', '00000000-0000-0000-0000-000000000003', '2024-06-01 10:00:00+00')`
	router := newLookupRouter(t, ctx, dsn, string(schema)+"\n"+fixtures)

	for _, tc := range []struct {
		path   string
		status int
		body   string
	}{
		{"/ads/1", http.StatusOK, `{
			"id": 1, "title": "sofa", "price_cents": 25000, "photo_url": "https://example.com/sofa.jpg",
			"user_id": "00000000-0000-0000-0000-000000000002", "created_at": "2024-05-01T09:00:00Z"
		}`},
		{"/ads/4294967297", http.StatusOK, `{
			"id": 4294967297, "title": "bike", "price_cents": 5000, "photo_url": "https://example.com/bike.jpg",
			"user_id": "00000000-0000-0000-0000-000000000003", "created_at": "2024-06-01T10:00:00Z"
		}`},
		{"/ads/101", http.StatusNotFound, ""},
		{"/ads/9223372036854775808", http.StatusBadRequest, ""}, // One above the signed 64-bit maximum.
	} {
		t.Run("GET "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, tc.path, nil))
			require.Equal(t, tc.status, rec.Code)
			if tc.status == http.StatusOK {
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				assert.JSONEq(t, tc.body, rec.Body.String())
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
