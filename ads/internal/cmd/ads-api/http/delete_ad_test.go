package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

func TestHandlerDeleteAd(t *testing.T) {
	t.Run("deletes only for the authenticated caller", func(t *testing.T) {
		caller, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		calls := 0
		router := NewRouter(Usecases{DeleteAd: func(ctx context.Context, id domain.AdID, owner domain.UserID) error {
			calls++
			want, _ := caller.Deadline()
			got, _ := ctx.Deadline()
			assert.Equal(t, want, got)
			cancel()
			assert.ErrorIs(t, ctx.Err(), context.Canceled)
			assert.Equal(t, domain.AdID(4294967297), id)
			assert.Equal(t, domain.UserID("caller"), owner)
			return nil
		}})

		req := httptest.NewRequestWithContext(caller, http.MethodDelete, "/ads/4294967297?user_id=other", strings.NewReader(`{"user_id":"other"}`))
		req.Header.Set("Authorization", " caller ")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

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
			router := NewRouter(Usecases{DeleteAd: func(context.Context, domain.AdID, domain.UserID) error {
				return tc.err
			}})
			req := httptest.NewRequest(http.MethodDelete, "/ads/42", nil)
			req.Header.Set("Authorization", "caller")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, tc.status, rec.Code)
			assert.Empty(t, rec.Body.String())
		})
	}
}

func TestDeleteAdUsesCallerFromContext(t *testing.T) {
	var received domain.UserID
	handler := handlerDeleteAd(func(_ context.Context, _ domain.AdID, owner domain.UserID) error {
		received = owner
		return nil
	})
	// A later header change must not override the caller recorded by RequireAuth.
	auth := middleware.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "other")
		handler.ServeHTTP(w, r)
	}))
	req := httptest.NewRequest(http.MethodDelete, "/ads/42", nil)
	req.SetPathValue("adID", "42")
	req.Header.Set("Authorization", "caller")
	rec := httptest.NewRecorder()
	auth.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	assert.Equal(t, domain.UserID("caller"), received)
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
			router := NewRouter(Usecases{DeleteAd: func(context.Context, domain.AdID, domain.UserID) error {
				t.Fatal("invalid requests must not reach the use case")
				return nil
			}})
			req := httptest.NewRequest(http.MethodDelete, "/ads/"+tc.id, nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, tc.status, rec.Code)
			assert.Empty(t, rec.Body.String())
		})
	}
}
