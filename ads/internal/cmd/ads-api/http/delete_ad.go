package http

import (
	"context"
	"errors"
	"io"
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
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if !validDeleteFraming(r) {
			middleware.CloseUnreadBody(rw, r)
			rw.WriteHeader(http.StatusBadRequest)
			return
		}

		id, err := adIDFromURL(r)
		if err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}

		if ctx.Err() != nil {
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}
		// A stalled stream and the database work share one slot and deadline.
		if !acquire(slots) {
			busy(rw)
			return
		}
		defer func() { <-slots }()
		if status := checkDeleteEOF(rw, r.WithContext(ctx)); status != 0 {
			rw.WriteHeader(status)
			return
		}
		if ctx.Err() != nil {
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}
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

// A parsed zero length alone doesn't establish that an HTTP/2 stream
// ended or that the original declaration was zero.
func validDeleteFraming(r *http.Request) bool {
	_, coded := r.Header["Transfer-Encoding"]
	lengths, declared := r.Header["Content-Length"]
	return !coded && len(r.TransferEncoding) == 0 && r.ContentLength == 0 &&
		(!declared || len(lengths) == 1 && lengths[0] == "0")
}

func checkDeleteEOF(w http.ResponseWriter, r *http.Request) int {
	if r.ProtoMajor >= 2 && r.Body != nil && r.Body != http.NoBody {
		ctl := http.NewResponseController(w)
		deadline, _ := r.Context().Deadline()
		if err := ctl.SetReadDeadline(deadline); err != nil {
			return http.StatusInternalServerError
		}
		var b [1]byte
		if n, err := r.Body.Read(b[:]); n != 0 || err != io.EOF {
			return http.StatusBadRequest
		}
		if err := ctl.SetReadDeadline(time.Time{}); err != nil {
			return http.StatusInternalServerError
		}
	}
	return 0
}
