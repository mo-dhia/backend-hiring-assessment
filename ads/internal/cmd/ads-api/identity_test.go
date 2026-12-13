package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	mockdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/mock"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

func TestIdentityConfig(t *testing.T) {
	t.Setenv("IDENTITY_URL", "")
	assert.Equal(t, "http://localhost:8081", Load().IdentityURL)
	t.Setenv("IDENTITY_URL", "http://users-api:8081")
	assert.Equal(t, "http://users-api:8081", Load().IdentityURL)

	for input, want := range map[string]time.Duration{
		"": 250 * time.Millisecond, "bad": 250 * time.Millisecond,
		"0": 250 * time.Millisecond, "-1s": 250 * time.Millisecond,
		"75ms": 75 * time.Millisecond, "1s": time.Second,
		"2s": 2 * time.Second, "30s": 2 * time.Second,
	} {
		t.Setenv("IDENTITY_TIMEOUT", input)
		assert.Equal(t, want, Load().IdentityTimeout, "IDENTITY_TIMEOUT=%q", input)
	}
}

func TestIdentityTransport(t *testing.T) {
	const limit = usecase.MaxIdentityLookups
	require.Equal(t, 64, limit)
	installed := http.DefaultTransport.(*http.Transport)
	assert.Equal(t, limit, installed.MaxIdleConnsPerHost)
	assert.Equal(t, limit, installed.MaxConnsPerHost)
	assert.GreaterOrEqual(t, installed.MaxIdleConns, limit)

	base := &http.Transport{MaxIdleConnsPerHost: 7, MaxConnsPerHost: 9, IdleConnTimeout: time.Minute}
	clone := identityTransport(base).(*http.Transport)
	require.NotSame(t, base, clone)
	assert.Equal(t, 7, clone.MaxIdleConnsPerHost)
	assert.Equal(t, 9, clone.MaxConnsPerHost)
	assert.Equal(t, time.Minute, clone.IdleConnTimeout)

	custom := &struct{ http.RoundTripper }{}
	assert.Same(t, custom, identityTransport(custom))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIdentityTimeoutWiring(t *testing.T) {
	const ms = time.Millisecond
	t.Setenv("IDENTITY_URL", "http://identity.invalid")
	for _, tc := range []struct {
		name, env                   string
		direct                      bool
		delay, callerLimit, elapsed time.Duration
		want                        string
	}{
		{"default", "", false, 500 * ms, 0, 250 * ms, "null"},
		{"override", "1s", false, 500 * ms, 0, 500 * ms, `"Sam"`},
		{"override expires", "1s", false, 1500 * ms, 0, time.Second, "null"},
		{"caller deadline", "1s", false, 500 * ms, 100 * ms, 100 * ms, ""},
		{"zero", "0", true, 500 * ms, 0, 250 * ms, "null"},
		{"negative", "-1s", true, 500 * ms, 0, 250 * ms, "null"},
		{"maximum", "2s", true, 3 * time.Second, 0, 2 * time.Second, "null"},
		{"above maximum", "30s", true, 3 * time.Second, 0, 2 * time.Second, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("IDENTITY_TIMEOUT", tc.env)
			cfg := Load()
			if tc.direct {
				cfg.IdentityTimeout = requireDuration(t, tc.env)
			}
			// Use virtual time for exact timeout boundaries. The database test
			// separately exercises the real transport through run.
			synctest.Test(t, func(t *testing.T) {
				old := http.DefaultTransport
				defer func() { http.DefaultTransport = old }()
				http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					assert.Equal(t, "http://identity.invalid/v1/users/seller", req.URL.String())
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-time.After(tc.delay):
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"user_id":"seller","nickname":"Sam"}`))}, nil
					}
				})
				store := mockdao.New(t)
				store.On("GetAdByID", mock.Anything, domain.AdID(7)).Return(domain.Ad{ID: 7, UserID: "seller"}, nil).Once()
				router := cfg.router(store)
				ctx := t.Context()
				if tc.callerLimit > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.callerLimit)
					defer cancel()
				}
				start := time.Now()
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/ads/7", nil))
				assert.Equal(t, tc.elapsed, time.Since(start))
				if tc.callerLimit > 0 {
					assert.Equal(t, http.StatusInternalServerError, rec.Code)
					assert.Empty(t, rec.Body.String())
					return
				}
				assertUsername(t, rec, tc.want)
			})
		})
	}
}

func requireDuration(t *testing.T, value string) time.Duration {
	t.Helper()
	duration, err := time.ParseDuration(value)
	require.NoError(t, err)
	return duration
}

func assertUsername(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		Username json.RawMessage `json:"username"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.JSONEq(t, want, string(body.Username))
}
