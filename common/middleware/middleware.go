package middleware

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
)

type contextKey string

const contextKeyUserID contextKey = "user_id"

// VerifyToken returns a trusted identity and space-separated permissions.
// A denied token has no identity. An error means verification is unavailable.
type VerifyToken func(context.Context, string) (model.UserID, string, error)

var tokenSyntax = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// RequireAuth verifies each request before its handler can read the upload.
// The service supplies constant realm and scope names.
func RequireAuth(verify VerifyToken, realm, scope string) func(http.Handler) http.Handler {
	challenge := `Bearer realm="` + realm + `"`
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			headers := r.Header.Values("Authorization")
			value := strings.Trim(r.Header.Get("Authorization"), " \t")
			if len(headers) > 1 || strings.Contains(value, ",") {
				RejectTokenRequest(w, r, realm)
				return
			}
			end := strings.IndexAny(value, " \t")
			if end < 0 {
				end = len(value)
			}
			if end != len("Bearer") || !strings.EqualFold(value[:end], "Bearer") {
				reject(w, r, http.StatusUnauthorized, challenge)
				return
			}
			token := strings.TrimLeft(value[end:], " ")
			if len(token) == 0 || len(token) > 4096 || !tokenSyntax.MatchString(token) {
				RejectTokenRequest(w, r, realm)
				return
			}
			if verify == nil || r.Context().Err() != nil {
				reject(w, r, http.StatusServiceUnavailable, "")
				return
			}

			// Finish verification before starting the handler's separate budget.
			ctx, cancel := context.WithTimeout(r.Context(), time.Second)
			id, granted, err := verify(ctx, token)
			stopped := ctx.Err() != nil
			cancel()
			switch {
			case err != nil || stopped || r.Context().Err() != nil:
				reject(w, r, http.StatusServiceUnavailable, "")
			case id == "":
				reject(w, r, http.StatusUnauthorized, challenge+`, error="invalid_token"`)
			case !slices.Contains(strings.Split(granted, " "), scope):
				reject(w, r, http.StatusForbidden, challenge+`, error="insufficient_scope", scope="`+scope+`"`)
			default:
				authorized := r.WithContext(context.WithValue(r.Context(), contextKeyUserID, id))
				authorized.Header = r.Header.Clone()
				authorized.Header.Del("Authorization")
				next.ServeHTTP(w, authorized)
			}
		})
	}
}

// RejectTokenRequest rejects malformed credentials or an unsupported transport.
func RejectTokenRequest(w http.ResponseWriter, r *http.Request, realm string) {
	reject(w, r, http.StatusBadRequest, `Bearer realm="`+realm+`", error="invalid_request"`)
}

func reject(w http.ResponseWriter, r *http.Request, status int, challenge string) {
	CloseUnreadBody(w, r)
	w.Header().Set("Cache-Control", "no-store")
	if challenge != "" {
		w.Header().Set("WWW-Authenticate", challenge)
	}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(status)
}

// UserIDFromRequest returns the authenticated user set by RequireAuth.
func UserIDFromRequest(r *http.Request) model.UserID {
	userID, _ := r.Context().Value(contextKeyUserID).(model.UserID)

	return userID
}

// CloseUnreadBody lets a handler answer without waiting for net/http to
// drain a stalled upload. HTTP/2 can end the stream independently.
func CloseUnreadBody(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor != 1 || r.ContentLength == 0 && len(r.TransferEncoding) == 0 {
		return
	}
	w.Header().Set("Connection", "close")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
}
