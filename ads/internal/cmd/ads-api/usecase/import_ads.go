package usecase

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

// ImportAdsFunc returns IDs in input order only after the whole batch commits.
type ImportAdsFunc func(context.Context, ImportAdsRequest) ([]domain.AdID, error)

type ImportAdsRequest struct {
	Key     string
	OwnerID domain.UserID
	Ads     []domain.AdContent
}

var ErrEmptyAd = errors.New("empty listing")

var ErrImportBusy = errors.New("import capacity or deadline exhausted")

// A deadline before Commit prevents the batch from being published.
func beforeCommit(ctx context.Context, err error) error {
	// A cancellation racing with a confirmed receipt result must not turn
	// a conflict or damaged receipt into a request to retry.
	if errors.Is(err, dao.ErrBadReceipt) || errors.Is(err, dao.ErrImportConflict) {
		return err
	}
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, dao.ErrBusy) {
		return ErrImportBusy
	}
	return err
}

// NewImportAdsFunc uses the request deadline throughout the transaction.
func NewImportAdsFunc(db dao.DAO, logger *slog.Logger) ImportAdsFunc {
	var warnings warning
	persist := importTransaction(db)
	return func(ctx context.Context, r ImportAdsRequest) ([]domain.AdID, error) {
		ids, err := persist(ctx, r)
		if errors.Is(err, dao.ErrBadReceipt) {
			warnings.report(func() { logger.Error("invalid import receipt") })
		}
		return ids, err
	}
}

func importTransaction(db dao.DAO) ImportAdsFunc {
	return func(ctx context.Context, req ImportAdsRequest) ([]domain.AdID, error) {
		ids := []domain.AdID{}
		if len(req.Ads) == 0 && req.Key == "" {
			return ids, nil
		}
		if ctx.Err() != nil {
			return nil, ErrImportBusy
		}
		empty := slices.ContainsFunc(req.Ads, domain.AdContent.Empty)
		if empty && req.Key == "" {
			return nil, ErrEmptyAd
		}
		tx, err := db.Begin(ctx)
		if err != nil {
			return nil, beforeCommit(ctx, err)
		}
		defer func() { _ = tx.Rollback() }()

		var batch dao.ImportBatch
		if req.Key != "" {
			batch = req.batch()
			prior, err := tx.ReserveImport(ctx, batch)
			if err != nil {
				return nil, beforeCommit(ctx, err)
			}
			if prior != nil {
				return prior, nil
			}
		}
		// Existing receipts predate content validation. A replay returns
		// the old IDs, and conflicts still win over a changed content rule.
		if empty {
			return nil, ErrEmptyAd
		}
		if len(req.Ads) > 0 {
			ids, err = tx.CreateAds(ctx, req.OwnerID, req.Ads)
			if err != nil {
				return nil, beforeCommit(ctx, err)
			}
		}
		if req.Key != "" {
			if err := tx.CompleteImport(ctx, batch, ids); err != nil {
				return nil, beforeCommit(ctx, err)
			}
		}
		if ctx.Err() != nil {
			return nil, ErrImportBusy
		}
		// A missing acknowledgement can leave a committed batch behind.
		// Only a confirmed server lock rejection is safe to call transient here.
		if err := tx.Commit(); err != nil {
			if errors.Is(err, dao.ErrBusy) {
				return nil, ErrImportBusy
			}
			return nil, err
		}
		return ids, nil
	}
}
