package usecase

import (
	"context"
	"errors"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

// ImportAdsFunc returns IDs in input order only after the whole batch commits.
type ImportAdsFunc func(context.Context, ImportAdsRequest) ([]domain.AdID, error)

type ImportAdsRequest struct {
	OwnerID domain.UserID
	Ads     []ImportItem
}

type ImportItem struct {
	Title      string
	PriceCents int64
	PhotoURL   string
}

var ErrImportBusy = errors.New("import capacity or deadline exhausted")

func lockUnavailable(err error) bool {
	var state interface{ SQLState() string }
	return errors.As(err, &state) && state.SQLState() == "55P03"
}

// A deadline before Commit prevents the batch from being published.
func beforeCommit(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || lockUnavailable(err) {
		return ErrImportBusy
	}
	return err
}

// NewImportAdsFunc uses the request deadline throughout the transaction.
func NewImportAdsFunc(db dao.DAO) ImportAdsFunc {
	return func(ctx context.Context, req ImportAdsRequest) ([]domain.AdID, error) {
		ids := make([]domain.AdID, 0, len(req.Ads))
		if len(req.Ads) == 0 {
			return ids, nil
		}
		if ctx.Err() != nil {
			return nil, ErrImportBusy
		}
		tx, err := db.Begin(ctx)
		if err != nil {
			return nil, beforeCommit(ctx, err)
		}
		defer func() { _ = tx.Rollback() }()

		for _, ad := range req.Ads {
			if ctx.Err() != nil {
				return nil, ErrImportBusy
			}
			id, err := tx.CreateAd(ctx, dao.CreateAdRequest{OwnerID: req.OwnerID, Title: ad.Title, PriceCents: ad.PriceCents, PhotoURL: ad.PhotoURL})
			if err != nil {
				return nil, beforeCommit(ctx, err)
			}
			ids = append(ids, id)
		}
		if ctx.Err() != nil {
			return nil, ErrImportBusy
		}
		// A missing acknowledgement can leave a committed batch behind.
		// Only a confirmed server lock rejection is safe to call transient here.
		if err := tx.Commit(); err != nil {
			if lockUnavailable(err) {
				return nil, ErrImportBusy
			}
			return nil, err
		}
		return ids, nil
	}
}
