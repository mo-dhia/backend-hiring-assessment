package http

import (
	"net/http"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

// Usecases groups the business functions the HTTP layer depends on.
type Usecases struct {
	ListAds   usecase.ListAdsFunc
	GetAd     usecase.GetAdByIDFunc
	DeleteAd  usecase.DeleteAdByIDFunc
	CreateAd  usecase.CreateAdFunc
	ImportAds usecase.ImportAdsFunc
}

// Only these handlers consume uploads. A mux redirect can have the same
// pattern as a registered route, but it won't have this handler type.
type upload struct{ http.Handler }

// NewRouter wires the routes of the API.
func NewRouter(usecases Usecases) http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /ads", handlerListAds(usecases.ListAds))
	mux.Handle("GET /ads/{adID}", handlerGetAd(usecases.GetAd))
	mux.Handle("DELETE /ads/{adID}", middleware.RequireAuth(handlerDeleteAd(usecases.DeleteAd)))
	mux.Handle("POST /ads", upload{middleware.RequireAuth(handlerCreateAd(usecases.CreateAd))})
	mux.Handle("POST /ads/import", upload{middleware.RequireAuth(handlerImportAds(usecases.ImportAds))})

	mux.HandleFunc("GET /health", func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.ProtoAtLeast(1, 1) {
			// HTTP/1.0 can lose transfer coding information before routing.
			w.Header().Set("Connection", "close")
			middleware.CloseUnreadBody(w, r)
			if r.Method == http.MethodPost || r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		} else if r.ProtoMajor == 1 && (r.ContentLength != 0 || len(r.TransferEncoding) != 0) {
			if !readsUpload(mux, r) {
				middleware.CloseUnreadBody(w, r)
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func readsUpload(mux *http.ServeMux, r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	handler, _ := mux.Handler(r)
	_, ok := handler.(upload)
	return ok
}
