package middleware

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
)

const (
	challenge = `Bearer realm="ads-api"`
	malformed = challenge + `, error="invalid_request"`
	refused   = challenge + `, error="invalid_token"`
	forbidden = challenge + `, error="insufficient_scope", scope="ads:write"`
	subject   = "aaaaaaaa-0000-0000-0000-000000000001"
)

type unopened struct{ t *testing.T }

func (u unopened) Read([]byte) (int, error) { u.t.Fatal("read before admission"); return 0, nil }

func TestRequireAuth(t *testing.T) {
	maxToken := strings.Repeat("a", 4096)
	for _, tc := range []struct {
		name    string
		headers []string
		token   string
		code    int
		want    string
	}{
		{"missing", nil, "", 401, challenge},
		{"blank", []string{" \t "}, "", 401, challenge},
		{"raw", []string{subject}, "", 401, challenge},
		{"other", []string{"Basic sample"}, "", 401, challenge},
		{"similar", []string{"BearerX sample"}, "", 401, challenge},
		{"duplicate", []string{"Bearer a", "Bearer a"}, "", 400, malformed},
		{"empty_duplicate", []string{"", "Bearer a"}, "", 400, malformed},
		{"combined", []string{"Bearer a, Bearer b"}, "", 400, malformed},
		{"mixed", []string{"Basic a, Bearer b"}, "", 400, malformed},
		{"empty", []string{"Bearer "}, "", 400, malformed},
		{"tab", []string{"Bearer\ta"}, "", 400, malformed},
		{"embedded", []string{"Bearer a b"}, "", 400, malformed},
		{"padding", []string{"Bearer ="}, "", 400, malformed},
		{"middle", []string{"Bearer a=b"}, "", 400, malformed},
		{"non_ascii", []string{"Bearer à"}, "", 400, malformed},
		{"oversize", []string{"Bearer " + maxToken + "="}, "", 400, malformed},
		{"upper_limit", []string{"Bearer " + maxToken}, maxToken, 204, ""},
		{"minimum", []string{"Bearer  0"}, "0", 204, ""},
		{"alphabet", []string{"\tbeAREr   aZ9-._~+/==  "}, "aZ9-._~+/==", 204, ""},
		{"inactive", []string{"Bearer denied"}, "denied", 401, refused},
		{"scope", []string{"Bearer wrong"}, "wrong", 403, forbidden},
		{"no_scope", []string{"Bearer absent"}, "absent", 403, forbidden},
		{"failure", []string{"Bearer failure"}, "failure", 503, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/ads", unopened{t})
			for _, h := range tc.headers {
				req.Header.Add("Authorization", h)
			}
			req.Header.Set("Idempotency-Key", "example")
			var verified context.Context
			calls, writes := 0, 0
			verify := func(ctx context.Context, token string) (model.UserID, string, error) {
				calls++
				require.Equal(t, tc.token, token)
				verified = ctx
				switch token {
				case "denied":
					return "", "ads:write", nil
				case "wrong":
					return subject, "ads:import ADS:WRITE ads:writer prefixads:write", nil
				case "absent":
					return subject, "", nil
				case "failure":
					return subject, "ads:write", errors.New("private response")
				}
				return subject, "read ads:write ads:import", nil
			}
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writes++
				require.ErrorIs(t, verified.Err(), context.Canceled)
				require.NoError(t, r.Context().Err())
				require.Equal(t, model.UserID(subject), UserIDFromRequest(r))
				require.Empty(t, r.Header.Values("Authorization"))
				require.Equal(t, "example", r.Header.Get("Idempotency-Key"))
				w.WriteHeader(204)
			})
			w := httptest.NewRecorder()
			RequireAuth(verify, "ads-api", "ads:write")(next).ServeHTTP(w, req)
			require.Equal(t, tc.code, w.Code)
			require.Empty(t, w.Body.Bytes())
			require.Equal(t, tc.headers, req.Header.Values("Authorization"))
			require.Empty(t, UserIDFromRequest(req))
			require.Equal(t, tc.want, w.Header().Get("WWW-Authenticate"))
			if tc.token == "" {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			if tc.code == 204 {
				require.Equal(t, 1, writes)
				require.Empty(t, w.Header())
			} else {
				require.Zero(t, writes)
				require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
				require.Equal(t, "close", w.Header().Get("Connection"))
				if tc.code == 503 {
					require.Equal(t, "1", w.Header().Get("Retry-After"))
				} else {
					require.Empty(t, w.Header().Values("Retry-After"))
				}
				require.NotContains(t, fmt.Sprint(w.Header()), "private response")
			}
		})
	}
	t.Run("cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for _, mode := range []string{"before", "during", "late", "earlier"} {
				parent, budget := time.Minute, time.Second
				if mode == "earlier" {
					parent, budget = 100*time.Millisecond, 100*time.Millisecond
				}
				ctx, cancel := context.WithTimeout(t.Context(), parent)
				if mode == "before" {
					cancel()
				}
				r := httptest.NewRequestWithContext(ctx, "POST", "/ads", nil)
				r.Header.Set("Authorization", "Bearer sample")
				calls := 0
				verify := func(child context.Context, _ string) (model.UserID, string, error) {
					calls++
					deadline, ok := child.Deadline()
					require.True(t, ok)
					require.Equal(t, budget, time.Until(deadline))
					if mode == "during" {
						cancel()
					} else {
						time.Sleep(budget + time.Millisecond)
					}
					require.Error(t, child.Err())
					return subject, "ads:write", nil
				}
				w := httptest.NewRecorder()
				RequireAuth(verify, "ads-api", "ads:write")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("dispatched after cancellation") })).ServeHTTP(w, r)
				if mode == "before" {
					require.Zero(t, calls)
				} else {
					require.Equal(t, 1, calls)
				}
				if mode == "late" {
					require.NoError(t, ctx.Err())
				}
				require.Equal(t, 503, w.Code, mode)
				require.Empty(t, w.Body.Bytes())
				require.Equal(t, http.Header{"Cache-Control": {"no-store"}, "Retry-After": {"1"}}, w.Header())
				cancel()
			}
		})
	})
}
