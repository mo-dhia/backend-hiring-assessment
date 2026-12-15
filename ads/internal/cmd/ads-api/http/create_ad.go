package http

import (
	"context"
	"encoding/json"
	"net/http"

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
		adID, err := createAd(r.Context(), usecase.CreateAdRequest{
			Title:      *body.Title,
			PriceCents: *body.PriceCents,
			PhotoURL:   *body.PhotoURL,
			OwnerID:    owner,
		})
		if err != nil {
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}

		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(rw).Encode(createAdResponse{ID: int64(adID)})
	}
}
