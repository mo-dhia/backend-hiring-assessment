package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()

	// Run the real migration in this session's temporary schema, even on a seeded database.
	_, err = tx.ExecContext(ctx, "SET LOCAL search_path = pg_temp")
	require.NoError(t, err)
	schema, err := os.ReadFile("migrations/001_create_tables.sql")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(schema))
	require.NoError(t, err)

	// A lookup stuck on zero returns a plausible 200. A truncated 64-bit ID collides with 1.
	_, err = tx.ExecContext(ctx, `INSERT INTO pg_temp.ads (id, title, price_cents, photo_url, user_id) VALUES
		(0, 'chair', 100, '', '00000000-0000-0000-0000-000000000001'),
		(1, 'sofa', 25000, '', '00000000-0000-0000-0000-000000000002'),
		(4294967297, 'bike', 5000, '', '00000000-0000-0000-0000-000000000003')`)
	require.NoError(t, err)

	router := adshttp.NewRouter(adshttp.Usecases{GetAd: usecase.NewGetAdByIDFunc(&DAO{tx: tx})})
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
		_, err := tx.ExecContext(ctx, "DROP TABLE pg_temp.ads")
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/ads/1", nil))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}
