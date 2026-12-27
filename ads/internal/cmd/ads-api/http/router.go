package http

import (
	"net/http"
	"net/url"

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

// A mux redirect can share a route's pattern. Mark the handlers that
// actually read the body so redirects can respond to unfinished uploads.
type upload struct{ http.Handler }

const (
	realm    = "ads-api"
	listPath = "/ads"
)

// NewRouter wires the routes of the API.
func NewRouter(verify middleware.VerifyToken, usecases Usecases) http.Handler {
	mux := http.NewServeMux()
	write := middleware.RequireAuth(verify, realm, "ads:write")
	batch := middleware.RequireAuth(verify, realm, "ads:import")

	mux.Handle("GET "+listPath, handlerListAds(usecases.ListAds))
	mux.Handle("GET /ads/{adID}", handlerGetAd(usecases.GetAd))
	mux.Handle("DELETE /ads/{adID}", write(handlerDeleteAd(usecases.DeleteAd)))
	mux.Handle("POST /ads", upload{write(handlerCreateAd(usecases.CreateAd))})
	mux.Handle("POST /ads/import", upload{batch(handlerImportAds(usecases.ImportAds))})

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
		} else if r.ProtoMajor == 1 && (r.ContentLength != 0 || len(r.TransferEncoding) != 0) && !readsUpload(mux, r) {
			middleware.CloseUnreadBody(w, r)
		}
		// Strip credentials before the mux can copy them into a redirect.
		clean := withoutQueryToken(r)
		if clean == nil {
			middleware.RejectTokenRequest(w, r, realm)
			return
		}
		if clean != r && goesToList(clean.URL) {
			// Removing a broken field must not turn a bad filter into a broader search.
			if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		mux.ServeHTTP(w, clean)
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
