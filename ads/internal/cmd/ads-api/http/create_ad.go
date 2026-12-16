package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

type createAdBody struct {
	Title      string `json:"title"`
	PriceCents int64  `json:"price_cents"`
	PhotoURL   string `json:"photo_url"`
}

type createAdResponse struct {
	ID int64 `json:"id"`
}

// handlerCreateAd serves POST /ads.
func handlerCreateAd(createAd usecase.CreateAdFunc) http.HandlerFunc {
	// Limit simultaneous manual writes on this router, independently of
	// the per-owner rolling quota and the import handler's write slots.
	writes := make(chan struct{}, 5)
	persist := func(ctx context.Context, req usecase.CreateAdRequest) (domain.AdID, error) {
		defer func() { <-writes }()
		return createAd(ctx, req)
	}
	return func(rw http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), writeBudget)
		defer cancel()
		data, ok := readUpload(rw, r.WithContext(ctx))
		if !ok {
			return
		}
		owner := middleware.UserIDFromRequest(r)
		var body struct {
			Title      *string `json:"title"`
			PriceCents *int64  `json:"price_cents"`
			PhotoURL   *string `json:"photo_url"`
		}
		if !decodeBody(data, &body) || body.Title == nil || body.PriceCents == nil || body.PhotoURL == nil ||
			!validText(*body.Title, *body.PhotoURL) || !domain.ValidOwnerUUID(owner) {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		if ctx.Err() != nil || !acquire(writes) {
			busy(rw)
			return
		}
		adID, err := persist(ctx, usecase.CreateAdRequest{
			Title:      *body.Title,
			PriceCents: *body.PriceCents,
			PhotoURL:   *body.PhotoURL,
			OwnerID:    owner,
		})
		var delay usecase.ManualDelay
		if errors.As(err, &delay) {
			status := http.StatusServiceUnavailable
			if delay.QuotaExceeded {
				status = http.StatusTooManyRequests
			}
			rw.Header().Set("Retry-After", strconv.FormatInt(delay.Seconds, 10))
			rw.WriteHeader(status)
			return
		}
		if err != nil {
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}

		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(rw).Encode(createAdResponse{ID: int64(adID)})
	}
}
