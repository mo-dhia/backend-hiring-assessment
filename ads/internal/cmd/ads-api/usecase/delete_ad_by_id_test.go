package usecase_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	mockdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/mock"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

func TestDeleteAdByID(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   domain.AdID
		err  error
	}{
		{"deletes the requested ad once", 4294967297, nil},
		{"preserves not found for a missing or foreign ad", 99, adsdao.ErrNotFound},
		{"propagates cancellation", 73, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			caller := mock.MatchedBy(func(got context.Context) bool { return got == ctx })
			const owner domain.UserID = "user-42"
			store := mockdao.New(t)
			store.On("DeleteAdByID", caller, tc.id, owner).Return(tc.err).Once()

			err := usecase.NewDeleteAdByIDFunc(store)(ctx, tc.id, owner)

			if tc.err == nil {
				require.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tc.err)
			assert.ErrorContains(t, err, tc.id.String())
		})
	}
}
