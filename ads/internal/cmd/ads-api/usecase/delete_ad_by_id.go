package usecase

import (
	"context"
	"fmt"

	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

type (
	// DeleteAdByIDFunc removes an ad owned by the caller. A missing or foreign ad
	// returns an error wrapping [adsdao.ErrNotFound].
	DeleteAdByIDFunc func(ctx context.Context, id domain.AdID, ownerID domain.UserID) error

	deleteAdByID struct {
		adDAO adsdao.DAO
	}
)

// NewDeleteAdByIDFunc returns a DeleteAdByIDFunc backed by the given DAO.
func NewDeleteAdByIDFunc(adDAO adsdao.DAO) DeleteAdByIDFunc {
	return deleteAdByID{adDAO: adDAO}.deleteAdByID
}

func (uc deleteAdByID) deleteAdByID(ctx context.Context, id domain.AdID, ownerID domain.UserID) error {
	if err := uc.adDAO.DeleteAdByID(ctx, id, ownerID); err != nil {
		return fmt.Errorf("unable to delete ad %s: %w", id, err)
	}

	return nil
}
