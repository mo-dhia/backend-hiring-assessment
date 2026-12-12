package main

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/postgres"
	adshttp "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/http"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

func TestDeleteAdByIDPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := newDeleteTestStore(t, ctx)
	router := adshttp.NewRouter(adshttp.Usecases{
		DeleteAd: usecase.NewDeleteAdByIDFunc(store),
		GetAd:    usecase.NewGetAdByIDFunc(store),
	})
	const owner = "aaaaaaaa-0000-0000-0000-000000000001"
	const other = "bbbbbbbb-0000-0000-0000-000000000002"
	const target = "/ads/4294967297"

	request := func(method, path, caller string) int {
		req := httptest.NewRequestWithContext(ctx, method, path, nil)
		if caller != "" {
			req.Header.Set("Authorization", caller)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}

	require.Equal(t, http.StatusUnauthorized, request(http.MethodDelete, target, ""))
	require.Equal(t, http.StatusNotFound, request(http.MethodDelete, target+"?user_id="+owner, other))
	require.Equal(t, http.StatusNotFound, request(http.MethodDelete, target, "invalid-owner"))
	require.Equal(t, http.StatusNotFound, request(http.MethodDelete, target, "\xff"))
	require.Equal(t, http.StatusOK, request(http.MethodGet, target, ""))

	require.Equal(t, http.StatusNoContent, request(http.MethodDelete, target, owner))
	assert.Equal(t, http.StatusNotFound, request(http.MethodGet, target, ""))
	assert.Equal(t, http.StatusNotFound, request(http.MethodDelete, target, owner))
	// Protect both another ad from this seller and an unrelated seller's ad.
	assert.Equal(t, http.StatusOK, request(http.MethodGet, "/ads/1", ""))
	assert.Equal(t, http.StatusOK, request(http.MethodGet, "/ads/2", ""))

	// PostgreSQL accepts compact UUIDs on creation. The same caller can delete the ad.
	assert.Equal(t, http.StatusNoContent, request(http.MethodDelete, "/ads/2", "bbbbbbbb000000000000000000000002"))
}

func TestConcurrentDeleteAdByIDPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := newDeleteTestStore(t, ctx)
	router := adshttp.NewRouter(adshttp.Usecases{DeleteAd: usecase.NewDeleteAdByIDFunc(store)})

	start := make(chan struct{})
	results := make(chan int, 2)
	for range 2 {
		go func() {
			req := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/ads/1", nil)
			req.Header.Set("Authorization", "AAAAAAAA-0000-0000-0000-000000000001")
			rec := httptest.NewRecorder()
			<-start
			router.ServeHTTP(rec, req)
			results <- rec.Code
		}()
	}
	close(start)

	assert.ElementsMatch(t, []int{http.StatusNoContent, http.StatusNotFound}, []int{<-results, <-results})
	_, err := store.GetAdByID(ctx, 1)
	assert.ErrorIs(t, err, adsdao.ErrNotFound)
}

func TestDeleteAdRollbackPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := newDeleteTestStore(t, ctx)
	tx, err := store.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	// A malformed caller must not abort the surrounding transaction.
	require.ErrorIs(t, tx.DeleteAdByID(ctx, 2, "bad\x00id"), adsdao.ErrNotFound)
	require.NoError(t, tx.DeleteAdByID(ctx, 2, "{bbbb-bbbb-0000-0000-0000-0000-0000-0002}"))
	_, err = tx.GetAdByID(ctx, 2)
	require.ErrorIs(t, err, adsdao.ErrNotFound)

	require.NoError(t, tx.Rollback())
	ad, err := store.GetAdByID(ctx, 2)
	require.NoError(t, err)
	assert.Equal(t, "sofa", ad.Title)
}

// Set ADS_TEST_DATABASE_URL to a test database that allows CREATE SCHEMA.
// Writes must be visible across pooled connections, so each test owns one schema.
func newDeleteTestStore(t *testing.T, ctx context.Context) *postgres.DAO {
	t.Helper()
	dsn := os.Getenv("ADS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ADS_TEST_DATABASE_URL to run the PostgreSQL integration test")
	}

	schema := pgx.Identifier{"delete_ad_" + rand.Text()}.Sanitize()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close(context.Background())) })

	_, err = conn.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := conn.Exec(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		assert.NoError(t, err)
	})

	migration, err := os.ReadFile("dao/postgres/migrations/001_create_tables.sql")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, string(migration))
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO ads (id, title, price_cents, photo_url, user_id) VALUES
		(1, 'chair', 100, '', 'aaaaaaaa-0000-0000-0000-000000000001'),
		(2, 'sofa', 200, '', 'bbbbbbbb-0000-0000-0000-000000000002'),
		(4294967297, 'bike', 300, '', 'aaaaaaaa-0000-0000-0000-000000000001')`)
	require.NoError(t, err)

	connStr := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(connStr) })
	store, err := postgres.New(ctx, connStr)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	return store
}
