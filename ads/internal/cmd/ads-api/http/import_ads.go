package http

import (
	"context"
	"encoding/json"
	"net/http"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

type importAdsBody struct {
	Ads []createAdBody `json:"ads"`
}

type importAdsResponse struct {
	IDs []int64 `json:"ids"`
}

func handlerImportAds(createAd usecase.CreateAdFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), writeBudget)
		defer cancel()
		data, ok := readUpload(rw, r.WithContext(ctx))
		if !ok {
			return
		}
		var body importAdsBody
		ownerID := middleware.UserIDFromRequest(r)
		if !decodeBody(data, &body) || len(body.Ads) > 0 && !domain.ValidOwnerUUID(ownerID) {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, item := range body.Ads {
			if !validText(item.Title, item.PhotoURL) {
				rw.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		if len(body.Ads) > 0 && ctx.Err() != nil {
			rw.Header().Set("Retry-After", "1")
			rw.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ids := make([]int64, 0, len(body.Ads))

		for _, item := range body.Ads {
			adID, err := createAd(ctx, usecase.CreateAdRequest{
				Title:      item.Title,
				PriceCents: item.PriceCents,
				PhotoURL:   item.PhotoURL,
				OwnerID:    ownerID,
			})
			if err != nil {
				rw.WriteHeader(http.StatusInternalServerError)
				return
			}

			ids = append(ids, int64(adID))
		}

		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(rw).Encode(importAdsResponse{IDs: ids})
	}
}
