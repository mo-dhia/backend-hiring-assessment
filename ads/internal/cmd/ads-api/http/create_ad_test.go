package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

func newCreateAdServer(fn usecase.CreateAdFunc) *httptest.Server {
	mux := http.NewServeMux()
	mux.Handle("POST /ads", middleware.RequireAuth(handlerCreateAd(fn)))
	return httptest.NewServer(mux)
}

func postJSON(t *testing.T, url string, body any, authHeader string) *http.Response {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func TestHandlerCreateAd(t *testing.T) {
	validBody := createAdBody{
		Title:      "mountain bike",
		PriceCents: 15000,
		PhotoURL:   "https://example.com/bike.jpg",
	}

	t.Run("returns 201 with ID on success", func(t *testing.T) {
		srv := newCreateAdServer(func(_ context.Context, req usecase.CreateAdRequest) (domain.AdID, error) {
			return domain.AdID(7), nil
		})
		defer srv.Close()

		resp := postJSON(t, srv.URL+"/ads", validBody, testOwner)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusCreated, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

		var got createAdResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		assert.Equal(t, int64(7), got.ID)
	})

	t.Run("passes authenticated user ID as owner to the usecase", func(t *testing.T) {
		var received usecase.CreateAdRequest
		srv := newCreateAdServer(func(_ context.Context, req usecase.CreateAdRequest) (domain.AdID, error) {
			received = req
			return domain.AdID(1), nil
		})
		defer srv.Close()

		resp := postJSON(t, srv.URL+"/ads", validBody, testOwner)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusCreated, resp.StatusCode)
		assert.Equal(t, domain.UserID(testOwner), received.OwnerID)
		assert.Equal(t, "mountain bike", received.Title)
		assert.Equal(t, int64(15000), received.PriceCents)
		assert.Equal(t, "https://example.com/bike.jpg", received.PhotoURL)
	})

	t.Run("returns 401 when Authorization header is missing", func(t *testing.T) {
		srv := newCreateAdServer(func(_ context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
			t.Fatal("usecase should not be called")
			return 0, nil
		})
		defer srv.Close()

		resp := postJSON(t, srv.URL+"/ads", validBody, "")
		defer resp.Body.Close()

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("returns 400 when body is invalid JSON", func(t *testing.T) {
		srv := newCreateAdServer(func(_ context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
			t.Fatal("usecase should not be called")
			return 0, nil
		})
		defer srv.Close()

		req, err := http.NewRequest(http.MethodPost, srv.URL+"/ads", bytes.NewBufferString("not json"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", testOwner)

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("returns 500 when the usecase errors", func(t *testing.T) {
		srv := newCreateAdServer(func(_ context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
			return 0, errors.New("db down")
		})
		defer srv.Close()

		resp := postJSON(t, srv.URL+"/ads", validBody, testOwner)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	})
}

const testOwner = "aaaaaaaa-0000-0000-0000-000000000001"
const zeroAd = `{"title":"","price_cents":0,"photo_url":""}`

func TestCreateBody(t *testing.T) {
	var calls int
	router := NewRouter(Usecases{CreateAd: func(ctx context.Context, req usecase.CreateAdRequest) (domain.AdID, error) {
		calls++
		require.Equal(t, usecase.CreateAdRequest{OwnerID: testOwner}, req)
		return 7, nil
	}})
	for _, tc := range []struct {
		body, owner string
		want        int
	}{
		{zeroAd, testOwner, 201}, {zeroAd + " ", testOwner, 201},
		{zeroAd, "invalid", 400}, {zeroAd, " \t ", 401},
		{"", testOwner, 400}, {"null", testOwner, 400}, {"{}", testOwner, 400},
		{`{"price_cents":0,"photo_url":""}`, testOwner, 400},
		{`{"title":"","photo_url":""}`, testOwner, 400},
		{`{"title":"","price_cents":0}`, testOwner, 400},
		{`{"title":"","title":null,"price_cents":0,"photo_url":""}`, testOwner, 400},
		{`{"title":"","price_cents":null,"photo_url":""}`, testOwner, 400},
		{`{"title":"","price_cents":0,"photo_url":null}`, testOwner, 400},
		{`{"title":"","price_cents":0,"photo_url":"","extra":1}`, testOwner, 400},
		{`{"title":"\u0000","price_cents":0,"photo_url":""}`, testOwner, 400},
		{`{"title":"","price_cents":0,"photo_url":"\u0000"}`, testOwner, 400},
		{zeroAd + zeroAd, testOwner, 400}, {zeroAd + "x", testOwner, 400},
		{zeroAd + strings.Repeat(" ", (1<<20)-len(zeroAd)), testOwner, 201},
		{zeroAd + strings.Repeat(" ", (1<<20)+1-len(zeroAd)), testOwner, 413},
		{strings.Replace(zeroAd, ":0", ":9223372036854775808", 1), testOwner, 400},
		{strings.Replace(zeroAd, ":0", ":-9223372036854775809", 1), testOwner, 400},
	} {
		before := calls
		req := httptest.NewRequest("POST", "/ads", strings.NewReader(tc.body))
		req.Header.Set("Authorization", tc.owner)
		req.Header.Set("Idempotency-Key", "ignored")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, tc.want, w.Code, "%.90s", tc.body)
		if tc.want == 201 {
			require.Equal(t, before+1, calls)
			require.JSONEq(t, `{"id":7}`, w.Body.String())
		} else {
			require.Equal(t, before, calls)
			require.Empty(t, w.Body.Bytes())
		}
	}
}

func TestWriteCallerContext(t *testing.T) {
	var owners []domain.UserID
	create := func(_ context.Context, r usecase.CreateAdRequest) (domain.AdID, error) {
		owners = append(owners, r.OwnerID)
		return 1, nil
	}
	for _, tc := range []struct {
		fn   http.Handler
		body string
	}{
		{handlerCreateAd(create), zeroAd}, {handlerImportAds(func(_ context.Context, r usecase.ImportAdsRequest) ([]domain.AdID, error) {
			owners = append(owners, r.OwnerID)
			return []domain.AdID{1}, nil
		}), `{"ads":[{}]}`},
	} {
		r := httptest.NewRequest("POST", "/ads", strings.NewReader(tc.body))
		r.Header.Set("Authorization", "  "+testOwner+"\t")
		w := httptest.NewRecorder()
		middleware.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("Authorization", "bbbbbbbb-0000-0000-0000-000000000002")
			tc.fn.ServeHTTP(w, r)
		})).ServeHTTP(w, r)
		require.Equal(t, 201, w.Code)
	}
	require.Equal(t, []domain.UserID{testOwner, testOwner}, owners)
}
