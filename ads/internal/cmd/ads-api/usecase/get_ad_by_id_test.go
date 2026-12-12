package usecase_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	mockdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/mock"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

func TestGetAdByID(t *testing.T) {
	ctx := context.Background()

	t.Run("returns the requested ad", func(t *testing.T) {
		m := mockdao.New(t)
		want := domain.Ad{ID: 42, Title: "bike", Price: 5000, UserID: "user-1"}
		m.On("GetAdByID", ctx, want.ID).Return(want, nil)

		got, err := usecase.NewGetAdByIDFunc(m)(ctx, want.ID)

		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("preserves the not found error", func(t *testing.T) {
		m := mockdao.New(t)
		id := domain.AdID(99)
		m.On("GetAdByID", ctx, id).Return(domain.Ad{}, adsdao.ErrNotFound)

		_, err := usecase.NewGetAdByIDFunc(m)(ctx, id)

		assert.ErrorIs(t, err, adsdao.ErrNotFound)
	})

	t.Run("preserves unexpected DAO errors", func(t *testing.T) {
		m := mockdao.New(t)
		id := domain.AdID(1)
		dbErr := errors.New("connection reset")
		m.On("GetAdByID", ctx, id).Return(domain.Ad{}, dbErr)

		_, err := usecase.NewGetAdByIDFunc(m)(ctx, id)

		assert.ErrorIs(t, err, dbErr)
	})
}
