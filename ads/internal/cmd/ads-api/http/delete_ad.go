package http

import (
	"context"
	"errors"
	"net/http"
	"time"

	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

// handlerDeleteAd serves DELETE /ads/{adID} behind RequireAuth.
func handlerDeleteAd(deleteAd usecase.DeleteAdByIDFunc) http.HandlerFunc {
	slots := make(chan struct{}, 2)
	return func(rw http.ResponseWriter, r *http.Request) {
		id, err := adIDFromURL(r)
		if err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}

		if !acquire(slots) {
			busy(rw)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		defer func() { <-slots }()
		err = deleteAd(ctx, id, middleware.UserIDFromRequest(r))
		switch {
		case err == nil:
			rw.WriteHeader(http.StatusNoContent)
		case errors.Is(err, adsdao.ErrNotFound):
			rw.WriteHeader(http.StatusNotFound)
		default:
			rw.WriteHeader(http.StatusInternalServerError)
		}
	}
}
