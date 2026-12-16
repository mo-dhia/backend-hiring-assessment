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
	"testing/synctest"
	"time"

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

// Re-enter the handler when it starts writing a response. Even a blocked
// client must have given up its write slot at this point.
type manualWriter struct {
	*httptest.ResponseRecorder
	onHeader func()
}

func (w manualWriter) WriteHeader(code int) {
	w.ResponseRecorder.WriteHeader(code)
	w.onHeader()
}

func TestManualQuotaHTTP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		var wantDeadline time.Time
		var outcome error
		var nested func()
		h := NewRouter(Usecases{CreateAd: func(ctx context.Context, req usecase.CreateAdRequest) (domain.AdID, error) {
			calls++
			actual, _ := ctx.Deadline()
			require.Equal(t, wantDeadline, actual)
			require.Equal(t, domain.UserID(testOwner), req.OwnerID)
			if outcome == context.Canceled {
				panic("interrupted")
			}
			if nested != nil {
				nested()
			}
			return 7, outcome
		}})
		request := func(body string) *http.Request {
			r := httptest.NewRequest("POST", "/ads", strings.NewReader(body))
			r.Header.Set("Authorization", " "+testOwner+" ")
			return r
		}
		for _, tc := range []struct {
			body  string
			want  int
			retry string
		}{
			{zeroAd, 503, "1"}, {"{", 400, ""}, {`{"title":"","price_cents":0,"photo_url":"","user_id":"other"}`, 400, ""},
		} {
			r := request(tc.body)
			r.Body = delayedEOF{r.Body}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			require.Equal(t, tc.want, w.Code)
			require.Equal(t, tc.retry, w.Header().Get("Retry-After"))
			require.Empty(t, w.Body.Bytes())
		}
		require.Zero(t, calls)
		wantDeadline = time.Now().Add(2 * time.Second)
		ctx, cancel := context.WithDeadline(t.Context(), wantDeadline)
		defer cancel()
		for _, tc := range []struct {
			err   error
			code  int
			delay string
		}{
			{usecase.ManualDelay{Seconds: 1 << 33, QuotaExceeded: true}, 429, "8589934592"},
			{usecase.ManualDelay{Seconds: 84123}, 503, "84123"},
			{usecase.ManualDelay{Seconds: 1}, 503, "1"},
			{context.DeadlineExceeded, 500, ""},
		} {
			outcome = tc.err
			w := httptest.NewRecorder()
			h.ServeHTTP(w, request(zeroAd).WithContext(ctx))
			require.Equal(t, tc.code, w.Code)
			require.Equal(t, tc.delay, w.Header().Get("Retry-After"))
			require.Empty(t, w.Body.Bytes())
		}
		wantDeadline = time.Now().Add(10 * time.Second)
		outcome = context.Canceled
		require.PanicsWithValue(t, "interrupted", func() { h.ServeHTTP(httptest.NewRecorder(), request(zeroAd)) })
		outcome = nil
		var next func(int)
		next = func(depth int) {
			w := manualWriter{httptest.NewRecorder(), func() {
				if depth > 1 {
					next(depth - 1)
				}
			}}
			h.ServeHTTP(w, request(zeroAd))
			require.Equal(t, 201, w.Code)
			require.JSONEq(t, `{"id":7}`, w.Body.String())
			require.Empty(t, w.Header().Values("Retry-After"))
		}
		next(6)
		require.Equal(t, 11, calls)

		// Re-enter during storage to prove all five slots survived every
		// error and the panic. The sixth request must fail before storage.
		depth := 0
		nested = func() {
			depth++
			defer func() { depth-- }()
			require.LessOrEqual(t, depth, 5)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, request(zeroAd))
			if depth == 5 {
				require.Equal(t, 503, w.Code)
				require.Equal(t, "1", w.Header().Get("Retry-After"))
				require.Empty(t, w.Body.Bytes())
			} else {
				require.Equal(t, 201, w.Code, "manual write slot lost")
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, request(zeroAd))
		require.Equal(t, 201, w.Code)
		require.Equal(t, 16, calls)
	})
}
