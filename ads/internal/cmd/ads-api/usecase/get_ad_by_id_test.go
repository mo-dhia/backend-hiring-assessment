package usecase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	mockdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/mock"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	usersclient "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg"
	mockusers "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg/mock"
)

func TestGetAdByID(t *testing.T) {
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	// Distinct cancelable contexts can compare equal under testify's deep comparison.
	caller := mock.MatchedBy(func(got context.Context) bool { return got == ctx })

	t.Run("returns the requested ad", func(t *testing.T) {
		m := mockdao.New(t)
		want := domain.Ad{ID: 42, Title: "bike", Price: 5000, UserID: "user-1"}
		adCall := m.On("GetAdByID", caller, want.ID).Return(want, nil).Once()
		users := mockusers.New(t)
		seller := usersclient.User{UserID: want.UserID, Nickname: " Zoë 🛴 "}
		users.On("GetUserByID", caller, want.UserID).Return(seller, nil).Once().NotBefore(adCall)

		got, err := usecase.NewGetAdByIDFunc(m, users, logger)(ctx, want.ID)

		require.NoError(t, err)
		assert.Equal(t, want, got.Ad)
		assert.Equal(t, &seller.Nickname, got.Username)
	})

	t.Run("preserves the not found error", func(t *testing.T) {
		m := mockdao.New(t)
		id := domain.AdID(99)
		m.On("GetAdByID", caller, id).Return(domain.Ad{}, adsdao.ErrNotFound).Once()

		_, err := usecase.NewGetAdByIDFunc(m, mockusers.New(t), logger)(ctx, id)

		assert.ErrorIs(t, err, adsdao.ErrNotFound)
		assert.ErrorContains(t, err, id.String())
	})

	t.Run("preserves unexpected DAO errors", func(t *testing.T) {
		m := mockdao.New(t)
		id := domain.AdID(7301)
		dbErr := errors.New("connection reset")
		m.On("GetAdByID", caller, id).Return(domain.Ad{}, dbErr).Once()

		_, err := usecase.NewGetAdByIDFunc(m, mockusers.New(t), logger)(ctx, id)

		assert.ErrorIs(t, err, dbErr)
		assert.ErrorContains(t, err, id.String())
	})
	ad := domain.Ad{ID: 7, UserID: "seller", Title: "bike"}
	for _, tc := range []struct {
		name string
		user usersclient.User
		err  error
	}{
		{"missing seller", usersclient.User{}, nil},
		{"different seller", usersclient.User{UserID: "other", Nickname: "Sam"}, nil},
		{"blank nickname", usersclient.User{UserID: ad.UserID, Nickname: " \t\u2003"}, nil},
		{"failed lookup with partial result", usersclient.User{UserID: ad.UserID, Nickname: "Sam"}, errors.New("incomplete")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, users := mockdao.New(t), mockusers.New(t)
			store.On("GetAdByID", caller, ad.ID).Return(ad, nil).Once()
			users.On("GetUserByID", caller, ad.UserID).Return(tc.user, tc.err).Once()
			got, err := usecase.NewGetAdByIDFunc(store, users, logger)(ctx, ad.ID)
			require.NoError(t, err)
			assert.Equal(t, usecase.AdDetail{Ad: ad}, got)
		})
	}

	t.Run("skips identity if the deadline passed during storage", func(t *testing.T) {
		expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancel()
		store := mockdao.New(t)
		store.On("GetAdByID", expired, ad.ID).Return(ad, nil).Once()
		_, err := usecase.NewGetAdByIDFunc(store, mockusers.New(t), logger)(expired, ad.ID)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("cancellation wins even when the user call succeeds", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		defer cancel()
		store, users := mockdao.New(t), mockusers.New(t)
		store.On("GetAdByID", canceled, ad.ID).Return(ad, nil).Once()
		users.On("GetUserByID", canceled, ad.UserID).Run(func(mock.Arguments) { cancel() }).
			Return(usersclient.User{UserID: ad.UserID, Nickname: "Sam"}, nil).Once()
		_, err := usecase.NewGetAdByIDFunc(store, users, logger)(canceled, ad.ID)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestUsernameWarnings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		ad := domain.Ad{ID: 42, Title: "sensitive title", UserID: "private-id"}
		store, users := mockdao.New(t), mockusers.New(t)
		store.On("GetAdByID", mock.Anything, ad.ID).Return(ad, nil)
		get := usecase.NewGetAdByIDFunc(store, users, logger)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		users.On("GetUserByID", ctx, ad.UserID).Run(func(mock.Arguments) { cancel() }).
			Return(usersclient.User{}, context.Canceled).Once()
		_, err := get(ctx, ad.ID)
		require.ErrorIs(t, err, context.Canceled)
		synctest.Wait()
		require.Empty(t, logs.String())

		check := func(reason string) {
			t.Helper()
			_, err := get(t.Context(), ad.ID)
			require.NoError(t, err)
			synctest.Wait()
			if reason == "" {
				assert.Empty(t, logs.String())
				return
			}
			var entry map[string]any
			require.NoError(t, json.Unmarshal(logs.Bytes(), &entry))
			delete(entry, "time")
			assert.Equal(t, map[string]any{"level": "WARN", "msg": "seller username unavailable", "reason": reason}, entry)
			logs.Reset()
		}

		users.On("GetUserByID", mock.Anything, ad.UserID).
			Return(usersclient.User{UserID: ad.UserID, Nickname: "private name"}, errors.New("private error")).Once()
		users.On("GetUserByID", mock.Anything, ad.UserID).
			Return(usersclient.User{UserID: "other", Nickname: "private name"}, nil).Times(3)
		check("lookup_failed")
		check("")                                 // Even a different reason shares the same warning budget.
		time.Sleep(time.Minute - time.Nanosecond) // Virtual time.
		check("")
		time.Sleep(time.Nanosecond)
		check("invalid_user")
	})
}
