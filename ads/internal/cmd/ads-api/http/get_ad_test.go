package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

func newGetAdServer(fn usecase.GetAdByIDFunc) *httptest.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /ads/{adID}", handlerGetAd(fn))

	return httptest.NewServer(mux)
}

func TestHandlerGetAd(t *testing.T) {
	createdAt := time.Date(2024, 1, 15, 12, 0, 0, 0, time.FixedZone("UTC+2", 2*60*60))

	t.Run("returns 200 with ad JSON on success", func(t *testing.T) {
		ad := domain.Ad{
			ID:        42,
			Title:     "mountain bike",
			Price:     15000,
			PhotoURL:  "https://example.com/bike.jpg",
			UserID:    "user-1",
			CreatedAt: createdAt,
		}
		srv := newGetAdServer(func(_ context.Context, id domain.AdID) (domain.Ad, error) {
			return ad, nil
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads/42")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

		var got getAdResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		assert.Equal(t, int64(42), got.ID)
		assert.Equal(t, "mountain bike", got.Title)
		assert.Equal(t, int64(15000), got.PriceCents)
		assert.Equal(t, "https://example.com/bike.jpg", got.PhotoURL)
		assert.Equal(t, "user-1", got.UserID)
		assert.Equal(t, createdAt.UTC(), got.CreatedAt)
	})

	t.Run("rejects invalid ad IDs before lookup", func(t *testing.T) {
		router := NewRouter(Usecases{GetAd: func(_ context.Context, _ domain.AdID) (domain.Ad, error) {
			t.Fatal("invalid IDs must not reach the use case")
			return domain.Ad{}, nil
		}})

		for _, id := range []string{"not-a-number", "9223372036854775808"} { // 2^63 overflows int64.
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ads/"+id, nil))
			assert.Equal(t, http.StatusBadRequest, rec.Code, "ad ID %q", id)
		}
	})

	t.Run("returns 404 when ad does not exist", func(t *testing.T) {
		srv := newGetAdServer(func(_ context.Context, _ domain.AdID) (domain.Ad, error) {
			return domain.Ad{}, adsdao.ErrNotFound
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads/99")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("returns 500 on unexpected usecase error", func(t *testing.T) {
		srv := newGetAdServer(func(_ context.Context, _ domain.AdID) (domain.Ad, error) {
			return domain.Ad{}, errors.New("db down")
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads/1")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("passes the full ID and request cancellation to the use case", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var receivedID domain.AdID
		router := NewRouter(Usecases{GetAd: func(got context.Context, id domain.AdID) (domain.Ad, error) {
			receivedID = id
			require.NoError(t, got.Err())
			cancel()
			assert.ErrorIs(t, got.Err(), context.Canceled)
			return domain.Ad{}, got.Err()
		}})

		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/ads/4294967297", nil)
		router.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, domain.AdID(4294967297), receivedID)
	})
}
