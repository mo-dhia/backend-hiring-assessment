package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
)

func adIDFromURL(r *http.Request) (domain.AdID, error) {
	raw := r.PathValue("adID")

	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ad id %q is not a number", raw)
	}

	return domain.AdID(id), nil
}

const (
	writeBudget  = 10 * time.Second
	maxBodyBytes = 1 << 20
)

// Read through EOF before decoding. The limit includes trailing whitespace
// and applies even if the client omitted Content-Length.
func readUpload(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	reject := func(code int) ([]byte, bool) {
		middleware.CloseUnreadBody(w, r)
		w.WriteHeader(code)
		return nil, false
	}
	if r.ContentLength > maxBodyBytes {
		return reject(http.StatusRequestEntityTooLarge)
	}
	controller := http.NewResponseController(w)
	deadline, _ := r.Context().Deadline()
	if err := controller.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return reject(http.StatusInternalServerError)
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err == nil {
		// EOF completes the upload. A deadline racing with it belongs to
		// the handler, after it has validated the completed document.
		_ = controller.SetReadDeadline(time.Time{})
		return data, true
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		return reject(http.StatusRequestEntityTooLarge)
	case errors.Is(err, os.ErrDeadlineExceeded) || r.Context().Err() != nil:
		return reject(http.StatusRequestTimeout)
	default:
		return reject(http.StatusBadRequest)
	}
}

func decodeBody(data []byte, target any) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

func validText(title, photo string) bool {
	return !strings.ContainsRune(title, 0) && !strings.ContainsRune(photo, 0)
}
