package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

func TestHandlerDeleteAd(t *testing.T) {
	t.Run("deadline", testDeleteDeadline)
	t.Run("complete body", func(t *testing.T) {
		req := httptest.NewRequest("DELETE", "/ads/42", strings.NewReader(`{"user_id":"other"}`))
		req.Header.Set("Authorization", fixtureBearer)
		rec := httptest.NewRecorder()
		calls := 0
		router := NewRouter(verifyFixture, Usecases{DeleteAd: func(context.Context, domain.AdID, domain.UserID) error { calls++; return nil }})
		router.ServeHTTP(rec, req)
		require.Zero(t, calls)
		require.Equal(t, 400, rec.Code)
		require.Empty(t, rec.Body.Bytes())
		require.Empty(t, rec.Header().Values("Retry-After"))
		require.Empty(t, rec.Header().Values("WWW-Authenticate"))
	})

	t.Run("deletes only for the authenticated caller", func(t *testing.T) {
		calls := 0
		router := NewRouter(verifyFixture, Usecases{DeleteAd: func(ctx context.Context, id domain.AdID, owner domain.UserID) error {
			calls++
			assert.NoError(t, ctx.Err())
			assert.Equal(t, domain.AdID(4294967297), id)
			assert.Equal(t, domain.UserID(testOwner), owner)
			return nil
		}})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/ads/4294967297?user_id=other", nil)
		req.Header.Set("Authorization", fixtureBearer)
		rec := &deleteRecorder{ResponseRecorder: httptest.NewRecorder()}
		router.ServeHTTP(rec, req)
		assert.Empty(t, rec.deadlines)

		assert.Equal(t, 1, calls)
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Empty(t, rec.Body.String())
	})

	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"missing or foreign ad", fmt.Errorf("delete: %w", adsdao.ErrNotFound), http.StatusNotFound},
		{"database failure", errors.New("internal database details"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRouter(verifyFixture, Usecases{DeleteAd: func(context.Context, domain.AdID, domain.UserID) error {
				return tc.err
			}})
			req := httptest.NewRequest(http.MethodDelete, "/ads/42", nil)
			req.Header.Set("Authorization", fixtureBearer)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, tc.status, rec.Code)
			assert.Empty(t, rec.Body.String())
		})
	}
}

func testDeleteDeadline(t *testing.T) {
	// Call the handler directly to model a caller stopping between a
	// successful permission check and dispatch to storage.
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		cause   error
		id      string
		status  int
	}{
		{"expired", 0, context.DeadlineExceeded, "1", 500},
		{"canceled", time.Minute, context.Canceled, "1", 500},
		{"malformed_id", 0, context.DeadlineExceeded, "bad", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			cancel()
			require.ErrorIs(t, ctx.Err(), tc.cause)
			req := httptest.NewRequestWithContext(ctx, "DELETE", "/ads/"+tc.id, nil)
			req.SetPathValue("adID", tc.id)
			rec := httptest.NewRecorder()
			calls := 0
			handlerDeleteAd(func(context.Context, domain.AdID, domain.UserID) error {
				calls++
				return nil
			}).ServeHTTP(rec, req)
			require.Zero(t, calls)
			require.Equal(t, tc.status, rec.Code)
			require.Empty(t, rec.Body.Bytes())
			require.Empty(t, rec.Header().Values("Retry-After"))
			require.Empty(t, rec.Header().Values("WWW-Authenticate"))
		})
	}

	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			parent, want time.Duration
			status       int
		}{
			{"default", time.Minute, 2 * time.Second, 500},
			{"earlier caller deadline", time.Second, time.Second, 500},
			{"caller cancellation", time.Minute, 2 * time.Second, 500},
			{"success", time.Minute, 2 * time.Second, 204},
		} {
			parent, cancel := context.WithTimeout(t.Context(), tc.parent)
			req := httptest.NewRequestWithContext(parent, "DELETE", "/ads/1", nil)
			req.Header.Set("Authorization", fixtureBearer)
			rec := httptest.NewRecorder()
			var dispatched context.Context
			router := NewRouter(verifyFixture, Usecases{DeleteAd: func(ctx context.Context, _ domain.AdID, _ domain.UserID) error {
				dispatched = ctx
				deadline, ok := ctx.Deadline()
				require.True(t, ok, tc.name)
				require.Equal(t, tc.want, time.Until(deadline), tc.name)
				require.NoError(t, ctx.Err())
				switch tc.name {
				case "success":
					return nil
				case "caller cancellation":
					cancel()
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				default:
					<-ctx.Done()
					require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				}
				return ctx.Err()
			}})
			router.ServeHTTP(rec, req)
			require.NotNil(t, dispatched)
			require.Error(t, dispatched.Err(), tc.name)
			require.Equal(t, tc.status, rec.Code, tc.name)
			require.Empty(t, rec.Header().Values("Retry-After"))
			require.Empty(t, rec.Body.Bytes())
			cancel()
		}
	})
}

func TestDeleteAdUsesCallerFromContext(t *testing.T) {
	var received domain.UserID
	handler := handlerDeleteAd(func(_ context.Context, _ domain.AdID, owner domain.UserID) error {
		received = owner
		return nil
	})
	// A later header change must not override the caller recorded by RequireAuth.
	auth := middleware.RequireAuth(verifyFixture, realm, "ads:write")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "other")
		handler.ServeHTTP(w, r)
	}))
	req := httptest.NewRequest(http.MethodDelete, "/ads/42", nil)
	req.SetPathValue("adID", "42")
	req.Header.Set("Authorization", fixtureBearer)
	rec := httptest.NewRecorder()
	auth.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	assert.Equal(t, domain.UserID(testOwner), received)
}

func TestDeleteAdRejectsInvalidRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		id     string
		auth   string
		status int
	}{
		{"missing credentials", "42", "", http.StatusUnauthorized},
		{"blank credentials", "42", "   ", http.StatusUnauthorized},
		{"authentication precedes parsing", "bad", "", http.StatusUnauthorized},
		{"malformed id", "bad", "caller", http.StatusBadRequest},
		{"id exceeds int64", "9223372036854775808", "caller", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRouter(verifyFixture, Usecases{DeleteAd: func(context.Context, domain.AdID, domain.UserID) error {
				t.Fatal("invalid requests must not reach the use case")
				return nil
			}})
			req := httptest.NewRequest(http.MethodDelete, "/ads/"+tc.id, nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", fixtureHeader(tc.auth))
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, tc.status, rec.Code)
			assert.Empty(t, rec.Body.String())
		})
	}
}
