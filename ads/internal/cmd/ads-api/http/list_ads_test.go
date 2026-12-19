package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

func newListAdsServer(fn usecase.ListAdsFunc) *httptest.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /ads", handlerListAds(fn))
	return httptest.NewServer(mux)
}

func TestHandlerListAds(t *testing.T) {
	createdAt := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)

	t.Run("returns 200 with ads JSON on success", func(t *testing.T) {
		ads := []domain.Ad{
			{ID: 1, Title: "bike", Price: 5000, PhotoURL: "https://example.com/bike.jpg", UserID: "user-1", CreatedAt: createdAt},
			{ID: 2, Title: "scooter", Price: 12000, PhotoURL: "https://example.com/scooter.jpg", UserID: "user-2", CreatedAt: createdAt},
		}
		srv := newListAdsServer(func(_ context.Context, _ usecase.ListAdsRequest) ([]domain.Ad, error) {
			return ads, nil
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{"ads":[
			{"id":1,"title":"bike","price_cents":5000,"photo_url":"https://example.com/bike.jpg","user_id":"user-1","created_at":"2024-03-01T12:00:00Z"},
			{"id":2,"title":"scooter","price_cents":12000,"photo_url":"https://example.com/scooter.jpg","user_id":"user-2","created_at":"2024-03-01T12:00:00Z"}
		]}`, string(body))
	})

	t.Run("returns 200 with empty ads array when no results", func(t *testing.T) {
		srv := newListAdsServer(func(_ context.Context, _ usecase.ListAdsRequest) ([]domain.Ad, error) {
			return nil, nil
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var got listAdsResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		assert.Empty(t, got.Ads)
	})

	t.Run("forwards query params to the usecase", func(t *testing.T) {
		var received usecase.ListAdsRequest
		srv := newListAdsServer(func(_ context.Context, req usecase.ListAdsRequest) ([]domain.Ad, error) {
			received = req
			return nil, nil
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads?title=bike&user_id=user-3&min_price_cents=1000&max_price_cents=50000")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "bike", received.Title)
		assert.Equal(t, domain.UserID("user-3"), received.OwnerID)
		assert.Equal(t, int64(1000), received.MinPriceCents)
		assert.Equal(t, int64(50000), received.MaxPriceCents)
	})

	t.Run("invalid_query", func(t *testing.T) {
		// Exercise the stock Go parser even if the developer has changed its limit.
		t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",urlmaxqueryparams=")
		atLimit := "min_price_cents=1" + strings.Repeat("&ref=x", 9999)
		for _, method := range []string{"GET", "HEAD"} {
			var calls []usecase.ListAdsRequest
			handler := handlerListAds(func(_ context.Context, req usecase.ListAdsRequest) ([]domain.Ad, error) {
				calls = append(calls, req)
				return nil, nil
			})
			check := func(query string, want *usecase.ListAdsRequest) {
				t.Helper()
				calls = nil
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(method, "/ads?"+query, nil))
				if want == nil {
					assert.Equal(t, 400, w.Code, method)
					assert.Empty(t, w.Body.Bytes(), method)
					assert.Empty(t, calls, method)
					return
				}
				assert.Equal(t, 200, w.Code, method)
				assert.Equal(t, []usecase.ListAdsRequest{*want}, calls, method)
			}
			check("min_price_cents=not-a-number", nil)
			check("max_price_cents=abc", nil)
			check("max_price_cents=%ZZ", nil)
			check("min_price_cents=1;max_price_cents=1", nil)
			check("min_price_cents=1&max_price_cents=%ZZ", nil)
			check("title=bike&tracking=%", nil)
			check("title=x%00", nil)
			check("title=v%E9lo", nil)
			check("title=%FF&title=v%C3%A9lo", nil)
			check("title=v%C3%A9lo&title=%FF", &usecase.ListAdsRequest{Title: "vélo"})
			check("title=a%3Bb%5C_&ref=ok", &usecase.ListAdsRequest{Title: `a;b\_`})
			check(atLimit, &usecase.ListAdsRequest{MinPriceCents: 1})
			check(atLimit+"&ref=x", nil)
		}
	})

	t.Run("returns 500 when the usecase errors", func(t *testing.T) {
		srv := newListAdsServer(func(_ context.Context, _ usecase.ListAdsRequest) ([]domain.Ad, error) {
			return nil, errors.New("db down")
		})
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/ads")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	})
}
