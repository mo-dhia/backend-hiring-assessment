package dao

import (
	"context"
	"time"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

// Store reads and writes ads. It is implemented both by the DAO, where every call is its own transaction, and by a Tx opened from it.
type Store interface {
	// CreateAd inserts an ad and returns its generated identifier.
	CreateAd(ctx context.Context, req CreateAdRequest) (domain.AdID, error)
	// GetAdByID returns a single ad, or ErrNotFound.
	GetAdByID(ctx context.Context, id domain.AdID) (domain.Ad, error)
	// DeleteAdByID removes the ad if both identifiers match, or returns ErrNotFound.
	DeleteAdByID(ctx context.Context, id domain.AdID, ownerID domain.UserID) error
	// SearchAds returns all ads matching the filters.
	SearchAds(ctx context.Context, req SearchAdsRequest) ([]domain.Ad, error)
}

// DAO stores and retrieves ads.
type DAO interface {
	Store
	// Begin opens a READ COMMITTED transaction. Every call made on the returned Tx is part of it, and the caller must end it with Commit or Rollback.
	Begin(ctx context.Context) (Tx, error)
}

// ManualQuota holds the database decision time and rounded-up delays in seconds.
// Check PauseSeconds first. Both delays must be zero to insert an ad.
type ManualQuota struct {
	CheckedAt    time.Time
	PauseSeconds int64
	RetrySeconds int64
}

// Tx is a Store scoped to an opened transaction.
type Tx interface {
	// CreateAds returns exactly one ID for each item, in request order.
	CreateAds(ctx context.Context, owner domain.UserID, items []domain.AdContent) ([]domain.AdID, error)
	// CheckManualQuota locks the owner until the transaction ends.
	CheckManualQuota(ctx context.Context, owner domain.UserID) (ManualQuota, error)
	// RecordManualPublication follows CreateAd. Pass the exact CheckedAt from
	// this owner's CheckManualQuota call in the same transaction.
	RecordManualPublication(ctx context.Context, id domain.AdID, owner domain.UserID, checkedAt time.Time) error
	// ReserveImport claims a new key (nil result) or returns its verified original IDs.
	ReserveImport(ctx context.Context, batch ImportBatch) ([]domain.AdID, error)
	CompleteImport(ctx context.Context, batch ImportBatch, ids []domain.AdID) error
	Store
	// Commit applies every change made through the transaction.
	Commit() error
	// Rollback discards every change made through the transaction. Calling it on an already committed transaction does nothing, so `defer func() { _ = tx.Rollback() }()` is a safe guard.
	Rollback() error
}

// SearchAdsRequest describes an ad search. Zero bounds and empty strings mean "no filter on this field".
type SearchAdsRequest struct {
	OwnerID       domain.UserID
	MinPriceCents int64
	MaxPriceCents int64
	Title         string
}

// CreateAdRequest carries the data needed to create an ad.
type CreateAdRequest struct {
	Title      string
	PriceCents int64
	PhotoURL   string
	OwnerID    domain.UserID
}

const (
	// ErrBusy reports a rejected write whose transaction cannot have committed.
	ErrBusy sentinelError = "write unavailable"
	// ErrNotFound is returned when no ad matches the requested identifiers.
	ErrNotFound sentinelError = "ad not found"
	// ErrUnknownOwner is returned when an ad references a user that does not exist.
	ErrUnknownOwner sentinelError = "unknown owner"
)

type sentinelError string

// Error implements the error interface.
func (e sentinelError) Error() string { return string(e) }

// ImportBatch identifies the logical request independently of its JSON spelling.
type ImportBatch struct {
	Owner                domain.UserID
	KeyHash, RequestHash [32]byte
	Count                int
}

const (
	ErrImportConflict sentinelError = "import key already used for different ads"
	ErrBadReceipt     sentinelError = "invalid import receipt"
)

// ErrPublicationClock means the publication stamp predates the quota check.
const ErrPublicationClock sentinelError = "inconsistent publication time"
