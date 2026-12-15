package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

const maxImportAds = 500

var importKey = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

type importAdsResponse struct {
	IDs []domain.AdID `json:"ids"`
}

type importHandler struct {
	reserveWrite    func() bool
	save            usecase.ImportAdsFunc
	uploads, writes chan struct{}
	decode          func([]byte) ([]usecase.ImportItem, int)
}

func handlerImportAds(save usecase.ImportAdsFunc) http.HandlerFunc {
	return newImportHandler(save).serve
}

func newImportHandler(save usecase.ImportAdsFunc) *importHandler {
	// One router shares a ten-connection pool with interactive requests.
	h := &importHandler{save: save, uploads: make(chan struct{}, 8), writes: make(chan struct{}, 2), decode: decodeImport}
	h.reserveWrite = func() bool { return acquire(h.writes) }
	return h
}

func acquire(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func busy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
}

func (h *importHandler) serve(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), writeBudget)
	defer cancel()
	// Check for overload before net/http sends 100 Continue.
	if len(h.writes) == cap(h.writes) || !acquire(h.uploads) {
		middleware.CloseUnreadBody(w, r)
		busy(w)
		return
	}
	uploading := true
	defer func() {
		if uploading {
			<-h.uploads
		}
	}()

	var key string
	if values := r.Header.Values("Idempotency-Key"); len(values) > 0 {
		if len(values) != 1 || !importKey.MatchString(values[0]) {
			middleware.CloseUnreadBody(w, r)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		key = values[0]
	}
	data, ok := readUpload(w, r.WithContext(ctx))
	if !ok {
		return
	}
	items, status := h.decode(data)
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	owner := middleware.UserIDFromRequest(r)
	if len(items) == 0 && key == "" {
		writeIDs(w, []domain.AdID{})
		return
	}
	if !domain.ValidOwnerUUID(owner) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Never queue decoded batches. Take a write slot before giving up the
	// upload slot. A slow reader of the response must hold neither.
	if ctx.Err() != nil || !h.reserveWrite() {
		busy(w)
		return
	}
	<-h.uploads
	uploading = false

	ids, err := h.persist(ctx, usecase.ImportAdsRequest{Key: key, OwnerID: owner, Ads: items})
	switch {
	case errors.Is(err, dao.ErrImportConflict):
		w.WriteHeader(http.StatusConflict)
	case errors.Is(err, usecase.ErrImportBusy):
		busy(w)
	case err != nil:
		w.WriteHeader(http.StatusInternalServerError)
	default:
		writeIDs(w, ids)
	}
}

func (h *importHandler) persist(ctx context.Context, req usecase.ImportAdsRequest) ([]domain.AdID, error) {
	defer func() { <-h.writes }()
	return h.save(ctx, req)
}

func writeIDs(w http.ResponseWriter, ids []domain.AdID) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(importAdsResponse{IDs: ids})
}

// Decode one item at a time so a short body containing many empty objects
// cannot allocate an unbounded slice. Keep the original JSON null defaults.
func decodeImport(data []byte) ([]usecase.ImportItem, int) {
	const bad = http.StatusBadRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	first, err := dec.Token()
	if err != nil || first != nil && first != json.Delim('{') {
		return nil, bad
	}
	var items []usecase.ImportItem
	if first != nil {
		if dec.More() {
			name, err := dec.Token()
			field, ok := name.(string)
			if err != nil || !ok || !strings.EqualFold(field, "ads") {
				return nil, bad
			}
			var status int
			items, status = decodeItems(dec, data)
			if status != 0 {
				return nil, status
			}
		}
		// A second field must be unknown or a duplicate ads array.
		if !consume(dec, '}') {
			return nil, bad
		}
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, bad
	}
	return items, 0
}

func decodeItems(dec *json.Decoder, data []byte) ([]usecase.ImportItem, int) {
	const bad = http.StatusBadRequest
	start, err := dec.Token()
	if err != nil {
		return nil, bad
	}
	if start == nil {
		return nil, 0
	}
	if start != json.Delim('[') {
		return nil, bad
	}
	var items []usecase.ImportItem
	for dec.More() {
		if len(items) == maxImportAds {
			// Check only for the start of another JSON value. A trailing
			// comma is invalid, but item 501 need not finish or fit in a float.
			const space = " \t\r\n"
			tail := bytes.TrimLeft(data[dec.InputOffset():], space)
			rest, comma := bytes.CutPrefix(tail, []byte(","))
			rest = bytes.TrimLeft(rest, space)
			if comma && len(rest) > 0 && strings.IndexByte(`{["-0123456789tfn`, rest[0]) >= 0 {
				return nil, http.StatusRequestEntityTooLarge
			}
			return nil, bad
		}
		var item createAdBody
		if err := dec.Decode(&item); err != nil || !validText(item.Title, item.PhotoURL) {
			return nil, bad
		}
		items = append(items, usecase.ImportItem{Title: item.Title, PriceCents: item.PriceCents, PhotoURL: item.PhotoURL})
	}
	if !consume(dec, ']') {
		return nil, bad
	}
	return items, 0
}

func consume(d *json.Decoder, want json.Delim) bool {
	v, err := d.Token()
	return err == nil && v == want
}
