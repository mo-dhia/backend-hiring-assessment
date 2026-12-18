package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
			ID:        9007199254740993,
			Title:     "mountain bike",
			Price:     15000,
			PhotoURL:  "https://example.com/bike.jpg",
			UserID:    "user-1",
			CreatedAt: createdAt,
		}
		srv := newGetAdServer(func(_ context.Context, _ domain.AdID, _ bool) (usecase.AdDetail, error) {
			name := "Alex"
			return usecase.AdDetail{Ad: ad, Username: &name}, nil
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads/9007199254740993?user_id=other")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"id":9007199254740993, "title":"mountain bike", "price_cents":15000,
			"photo_url":"https://example.com/bike.jpg", "user_id":"user-1",
			"created_at":"2024-01-15T10:00:00Z", "username":"Alex"
		}`, string(body))
		// JSONEq decodes numbers as float64. Check the exact ID beyond 2^53.
		var got getAdResponse
		require.NoError(t, json.Unmarshal(body, &got))
		assert.Equal(t, int64(ad.ID), got.ID)
	})

	t.Run("keeps an explicit null when the username is unavailable", func(t *testing.T) {
		router := NewRouter(nil, Usecases{GetAd: func(context.Context, domain.AdID, bool) (usecase.AdDetail, error) {
			return usecase.AdDetail{Ad: domain.Ad{ID: 1, UserID: "seller"}}, nil
		}})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ads/1", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `{"id":1,"title":"","price_cents":0,"photo_url":"","user_id":"seller",
			"created_at":"0001-01-01T00:00:00Z","username":null}`, rec.Body.String())
	})

	t.Run("rejects invalid ad IDs before lookup", func(t *testing.T) {
		router := NewRouter(nil, Usecases{GetAd: func(_ context.Context, _ domain.AdID, _ bool) (usecase.AdDetail, error) {
			t.Fatal("invalid IDs must not reach the use case")
			return usecase.AdDetail{}, nil
		}})

		for _, id := range []string{"not-a-number", "9223372036854775808"} { // 2^63 overflows int64.
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ads/"+id, nil))
			assert.Equal(t, http.StatusBadRequest, rec.Code, "ad ID %q", id)
		}
	})

	t.Run("returns 404 when ad does not exist", func(t *testing.T) {
		srv := newGetAdServer(func(_ context.Context, _ domain.AdID, _ bool) (usecase.AdDetail, error) {
			return usecase.AdDetail{}, fmt.Errorf("lookup: %w", adsdao.ErrNotFound)
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads/99")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("returns 500 on unexpected usecase error", func(t *testing.T) {
		srv := newGetAdServer(func(_ context.Context, _ domain.AdID, _ bool) (usecase.AdDetail, error) {
			return usecase.AdDetail{}, errors.New("db down")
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
		router := NewRouter(nil, Usecases{GetAd: func(got context.Context, id domain.AdID, _ bool) (usecase.AdDetail, error) {
			receivedID = id
			require.NoError(t, got.Err())
			cancel()
			assert.ErrorIs(t, got.Err(), context.Canceled)
			return usecase.AdDetail{}, got.Err()
		}})

		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/ads/4294967297", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, domain.AdID(4294967297), receivedID)
	})
}
