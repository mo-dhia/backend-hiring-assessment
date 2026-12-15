package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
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

func newImportAdsServer(fn usecase.CreateAdFunc) *httptest.Server {
	mux := http.NewServeMux()
	mux.Handle("POST /ads/import", middleware.RequireAuth(handlerImportAds(fn)))
	return httptest.NewServer(mux)
}

func TestHandlerImportAds(t *testing.T) {
	t.Run("returns 201 with all generated IDs on success", func(t *testing.T) {
		ids := []domain.AdID{10, 11, 12}
		call := 0
		srv := newImportAdsServer(func(_ context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
			id := ids[call]
			call++
			return id, nil
		})
		defer srv.Close()

		body := importAdsBody{Ads: []createAdBody{
			{Title: "bike", PriceCents: 5000, PhotoURL: "https://example.com/bike.jpg"},
			{Title: "scooter", PriceCents: 8000, PhotoURL: "https://example.com/scooter.jpg"},
			{Title: "car", PriceCents: 200000, PhotoURL: "https://example.com/car.jpg"},
		}}
		resp := postJSON(t, srv.URL+"/ads/import", body, testOwner)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusCreated, resp.StatusCode)

		var got importAdsResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		assert.Equal(t, []int64{10, 11, 12}, got.IDs)
	})

	t.Run("passes authenticated user ID as owner for every ad", func(t *testing.T) {
		var received []usecase.CreateAdRequest
		srv := newImportAdsServer(func(_ context.Context, req usecase.CreateAdRequest) (domain.AdID, error) {
			received = append(received, req)
			return domain.AdID(len(received)), nil
		})
		defer srv.Close()

		body := importAdsBody{Ads: []createAdBody{
			{Title: "bike", PriceCents: 5000, PhotoURL: "https://example.com/bike.jpg"},
			{Title: "scooter", PriceCents: 8000, PhotoURL: "https://example.com/scooter.jpg"},
		}}
		resp := postJSON(t, srv.URL+"/ads/import", body, testOwner)
		defer resp.Body.Close()

		require.Equal(t, http.StatusCreated, resp.StatusCode)
		require.Len(t, received, 2)
		assert.Equal(t, domain.UserID(testOwner), received[0].OwnerID)
		assert.Equal(t, domain.UserID(testOwner), received[1].OwnerID)
	})

	t.Run("returns 201 with empty IDs when body has no ads", func(t *testing.T) {
		srv := newImportAdsServer(func(_ context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
			t.Fatal("usecase should not be called")
			return 0, nil
		})
		defer srv.Close()

		resp := postJSON(t, srv.URL+"/ads/import", importAdsBody{Ads: []createAdBody{}}, testOwner)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusCreated, resp.StatusCode)

		var got importAdsResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		assert.Empty(t, got.IDs)
	})

	t.Run("returns 401 when Authorization header is missing", func(t *testing.T) {
		srv := newImportAdsServer(func(_ context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
			t.Fatal("usecase should not be called")
			return 0, nil
		})
		defer srv.Close()

		resp := postJSON(t, srv.URL+"/ads/import", importAdsBody{}, "")
		defer resp.Body.Close()

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("returns 400 on invalid body", func(t *testing.T) {
		srv := newImportAdsServer(func(_ context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
			t.Fatal("usecase should not be called")
			return 0, nil
		})
		defer srv.Close()

		req, err := http.NewRequest(http.MethodPost, srv.URL+"/ads/import", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", testOwner)

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("returns 500 and stops on first usecase error", func(t *testing.T) {
		call := 0
		srv := newImportAdsServer(func(_ context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
			call++
			if call == 2 {
				return 0, errors.New("db down")
			}
			return domain.AdID(call), nil
		})
		defer srv.Close()

		body := importAdsBody{Ads: []createAdBody{
			{Title: "bike", PriceCents: 5000, PhotoURL: "https://example.com/bike.jpg"},
			{Title: "scooter", PriceCents: 8000, PhotoURL: "https://example.com/scooter.jpg"},
			{Title: "car", PriceCents: 200000, PhotoURL: "https://example.com/car.jpg"},
		}}
		resp := postJSON(t, srv.URL+"/ads/import", body, testOwner)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Empty(t, data, "the client receives no IDs for earlier writes")
		assert.Equal(t, 2, call)
	})
}

func TestImportAdsBody(t *testing.T) {
	send := func(input, owner, media string) (*httptest.ResponseRecorder, []usecase.CreateAdRequest) {
		var writes []usecase.CreateAdRequest
		router := NewRouter(Usecases{CreateAd: func(_ context.Context, ad usecase.CreateAdRequest) (domain.AdID, error) {
			writes = append(writes, ad)
			return domain.AdID(10 - len(writes)), nil
		}})
		req := httptest.NewRequest(http.MethodPost, "/ads/import", strings.NewReader(input))
		// Call the router directly so the HTTP transport cannot trim the header first.
		if owner != "" {
			req.Header.Set("Authorization", owner)
		}
		if media != "" {
			req.Header.Set("Content-Type", media)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec, writes
	}

	for _, tc := range []struct {
		name   string
		owner  string
		input  string
		status int
	}{
		{"missing caller before decode", "", "{", 401},
		{"blank caller before decode", " \t ", "{", 401},
		{"malformed", testOwner, "{", 400},
		{"unknown field", testOwner, `{"extra":true}`, 400},
		{"owner override", testOwner, `{"ads":[{},{"user_id":"other"}]}`, 400},
		{"wrong type", testOwner, `{"ads":[{},{"price_cents":"1"}]}`, 400},
		{"overflow", testOwner, `{"ads":[{},{"price_cents":9223372036854775808}]}`, 400},
		{"underflow", testOwner, `{"ads":[{},{"price_cents":-9223372036854775809}]}`, 400},
		{"null body", testOwner, "null", 201},
		{"missing array", testOwner, "{}", 201},
		{"null array", testOwner, `{"ads":null}`, 201},
		{"empty batch accepts nonblank owner", "invalid", `{"ads":[]}`, 201},
		{"rejects trailing value", testOwner, `{} {"ads":[{}]}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, writes := send(tc.input, tc.owner, "application/json")
			require.Empty(t, writes)
			require.Equal(t, tc.status, rec.Code)
			if tc.status == http.StatusCreated {
				require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				require.JSONEq(t, `{"ids":[]}`, rec.Body.String())
			} else {
				require.Empty(t, rec.Body.Bytes())
			}
		})
	}

	const batch = `{"ads":[null, {}, {"title":null,"price_cents":null,"photo_url":null},
		{"Title":"low","price_cents":-9223372036854775808},{"title":"high","price_cents":9223372036854775807}]}`
	for _, media := range []string{"", "text/plain"} {
		rec, writes := send(batch, "  "+testOwner+"\t", media)
		require.Equal(t, http.StatusCreated, rec.Code)
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		require.JSONEq(t, `{"ids":[9,8,7,6,5]}`, rec.Body.String())
		require.Equal(t, []usecase.CreateAdRequest{
			{OwnerID: testOwner}, {OwnerID: testOwner}, {OwnerID: testOwner},
			{OwnerID: testOwner, Title: "low", PriceCents: math.MinInt64},
			{OwnerID: testOwner, Title: "high", PriceCents: math.MaxInt64},
		}, writes)
	}
}
