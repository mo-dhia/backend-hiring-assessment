package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	usersclient "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg"
)

// MaxIdentityLookups bounds concurrent seller lookups per shared detail handler.
const MaxIdentityLookups = 64

type (
	// AdDetail adds the current seller nickname to an ad. A nil Username
	// means the name was unavailable when the ad was read.
	AdDetail struct {
		domain.Ad
		Username *string
	}

	// GetAdByIDFunc returns the requested ad. If it is missing, the error wraps [adsdao.ErrNotFound].
	GetAdByIDFunc func(ctx context.Context, id domain.AdID, includeUsername bool) (AdDetail, error)

	getAdByID struct {
		adDAO    adsdao.DAO
		users    usersclient.UserClient
		slots    chan struct{}
		logger   *slog.Logger
		warnings warning
	}
)

// NewGetAdByIDFunc builds one shared lookup for the lifetime of the router.
func NewGetAdByIDFunc(adDAO adsdao.DAO, users usersclient.UserClient, logger *slog.Logger) GetAdByIDFunc {
	uc := &getAdByID{
		adDAO:  adDAO,
		users:  users,
		slots:  make(chan struct{}, MaxIdentityLookups),
		logger: logger,
	}
	return uc.getAdByID
}

func (uc *getAdByID) getAdByID(ctx context.Context, id domain.AdID, includeUsername bool) (AdDetail, error) {
	found, err := uc.adDAO.GetAdByID(ctx, id)
	if err != nil {
		return AdDetail{}, fmt.Errorf("unable to get ad %s: %w", id, err)
	}
	if err := ctx.Err(); err != nil {
		return AdDetail{}, err
	}

	// A slow identity service must not queue readers behind other lookups.
	detail := AdDetail{Ad: found}
	if !includeUsername {
		return detail, nil
	}
	select {
	case uc.slots <- struct{}{}:
		defer func() { <-uc.slots }()
	default:
		return uc.unavailable(ctx, detail, "capacity")
	}

	seller, err := uc.users.GetUserByID(ctx, found.UserID)
	if err != nil {
		return uc.unavailable(ctx, detail, "lookup_failed")
	}
	if seller.UserID != found.UserID || strings.TrimSpace(seller.Nickname) == "" {
		return uc.unavailable(ctx, detail, "invalid_user")
	}
	if err := ctx.Err(); err != nil {
		return AdDetail{}, err
	}
	detail.Username = &seller.Nickname
	return detail, nil
}

func (uc *getAdByID) unavailable(ctx context.Context, detail AdDetail, reason string) (AdDetail, error) {
	if err := ctx.Err(); err != nil {
		return AdDetail{}, err
	}

	uc.warnings.report(func() { uc.logger.Warn("seller username unavailable", "reason", reason) })
	return detail, nil
}
