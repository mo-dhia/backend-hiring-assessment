package usecase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"

	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

type (
	// CreateAdFunc creates an ad owned by the calling user.
	CreateAdFunc func(ctx context.Context, req CreateAdRequest) (domain.AdID, error)

	// CreateAdRequest describes the ad to create. OwnerID is the caller supplied by the middleware.
	CreateAdRequest struct {
		Title      string
		PriceCents int64
		PhotoURL   string
		OwnerID    domain.UserID
	}

	createAd struct {
		adDAO adsdao.DAO
	}
)

// NewCreateAdFunc returns a CreateAdFunc backed by the given DAO.
func NewCreateAdFunc(adDAO adsdao.DAO) CreateAdFunc {
	return createAd{adDAO: adDAO}.createAd
}

// ManualDelay is a confirmed refusal. Only a full owner allowance warrants
// a quota response. A maintenance pause can apply even to a new owner.
type ManualDelay struct {
	Seconds       int64
	QuotaExceeded bool
}

func (d ManualDelay) Error() string {
	if d.QuotaExceeded {
		return "manual publication quota exhausted"
	}
	return "manual publication temporarily unavailable"
}

func manualFailure(ctx context.Context, err error) error {
	// Cancellation can race with automatic rollback or connection disposal.
	// Preserve a confirmed storage error even if the caller has since left.
	interrupted := ctx.Err() != nil && (errors.Is(err, sql.ErrTxDone) || errors.Is(err, driver.ErrBadConn))
	if interrupted || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || lockUnavailable(err) {
		return ManualDelay{Seconds: 1}
	}
	return err
}

func (uc createAd) createAd(ctx context.Context, req CreateAdRequest) (domain.AdID, error) {
	if ctx.Err() != nil {
		return 0, ManualDelay{Seconds: 1}
	}
	tx, err := uc.adDAO.Begin(ctx)
	if err != nil {
		return 0, manualFailure(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	q, err := tx.CheckManualQuota(ctx, req.OwnerID)
	if err != nil {
		return 0, manualFailure(ctx, err)
	}
	if q.PauseSeconds > 0 {
		return 0, ManualDelay{Seconds: q.PauseSeconds}
	}
	if q.RetrySeconds > 0 {
		return 0, ManualDelay{Seconds: q.RetrySeconds, QuotaExceeded: true}
	}
	if ctx.Err() != nil {
		return 0, ManualDelay{Seconds: 1}
	}
	id, err := tx.CreateAd(ctx, adsdao.CreateAdRequest(req))
	if err != nil {
		return 0, manualFailure(ctx, err)
	}
	if err := tx.RecordManualPublication(ctx, id, req.OwnerID, q.CheckedAt); err != nil {
		return 0, manualFailure(ctx, err)
	}
	if ctx.Err() != nil {
		return 0, ManualDelay{Seconds: 1}
	}
	// A lost confirmation can leave both rows committed. Only an explicit
	// lock rejection is safe to retry once Commit has been attempted.
	if err := tx.Commit(); err != nil {
		if lockUnavailable(err) {
			return 0, ManualDelay{Seconds: 1}
		}
		return 0, err
	}
	return id, nil
}
