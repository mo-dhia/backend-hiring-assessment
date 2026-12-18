package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	const bob = "00000000-0000-0000-0000-000000000002"
	const carol = "00000000-0000-0000-0000-000000000003"
	var calls atomic.Int32
	users := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Empty(t, r.Header.Get("Authorization"))
		switch r.RequestURI {
		case "/v1/users/" + bob:
			// Slower than the default client timeout but within the override.
			select {
			case <-r.Context().Done():
				return
			case <-time.After(500 * time.Millisecond):
				fmt.Fprintf(w, `{"user_id":%q,"nickname":"bob"}`, bob)
			}
		case "/v1/users/" + carol:
			fmt.Fprintf(w, `{"user_id":%q,"nickname":"carol"}`, carol)
		default:
			t.Errorf("unexpected seller request %s", r.RequestURI)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer users.Close()
	t.Setenv("IDENTITY_URL", users.URL)
	setup := string(schema) + "\n" + fixtures
	const sofa = `{
		"id": 1, "title": "sofa", "price_cents": 25000, "photo_url": "https://example.com/sofa.jpg",
		"user_id": "00000000-0000-0000-0000-000000000002", "created_at": "2024-05-01T09:00:00Z", "username":"bob"
	}`

	// Substitute only the listener. Exercise the environment, pool and client
	// constructed at startup for each request, including the timeout override.
	check := func(t *testing.T, path, initSQL, timeout string, status int, body string) {
		t.Helper()
		t.Setenv("DATABASE_URL", lookupDSN(t, dsn, initSQL))
		t.Setenv("IDENTITY_TIMEOUT", timeout)
		before := calls.Load()
		rec := httptest.NewRecorder()
		clearAuthEnv(t)
		err := run(func(_ context.Context, _ string, router http.Handler) error {
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, path+"?user_id="+carol, nil)
			req.Header.Set("Authorization", carol)
			router.ServeHTTP(rec, req)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, status, rec.Code)
		if status == http.StatusOK {
			assert.Equal(t, before+1, calls.Load())
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			assert.JSONEq(t, body, rec.Body.String())
		} else {
			assert.Equal(t, before, calls.Load())
			assert.Empty(t, rec.Body.String())
		}
	}

	t.Run("GET /ads/1", func(t *testing.T) {
		check(t, "/ads/1", setup, "", http.StatusOK, strings.Replace(sofa, `"bob"`, "null", 1))
		check(t, "/ads/1", setup, "1s", http.StatusOK, sofa)
	})
	t.Run("GET /ads/4294967297", func(t *testing.T) {
		check(t, "/ads/4294967297", setup, "1s", http.StatusOK, `{
			"id": 4294967297, "title": "bike", "price_cents": 5000, "photo_url": "https://example.com/bike.jpg",
			"user_id": "00000000-0000-0000-0000-000000000003", "created_at": "2024-06-01T10:00:00Z", "username":"carol"
		}`)
	})
	t.Run("GET /ads/101", func(t *testing.T) {
		check(t, "/ads/101", setup, "", http.StatusNotFound, "")
	})
	t.Run("query failure returns 500", func(t *testing.T) {
		check(t, "/ads/1", "", "", http.StatusInternalServerError, "")
	})
}

// Every pooled connection gets a private temporary schema. The pool closes
// on return from run, removing its fixtures.
func lookupDSN(t *testing.T, dsn, setup string) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.AfterConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
		return conn.Exec(ctx, "SET search_path = pg_temp;\n"+setup).Close()
	}
	connStr := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(connStr) })
	return connStr
}
