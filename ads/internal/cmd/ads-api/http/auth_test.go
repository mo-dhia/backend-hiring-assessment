package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
)

const fixtureBearer = "Bearer sample"

func fixtureHeader(owner string) string {
	switch strings.TrimSpace(owner) {
	case "":
		return owner
	case "invalid", "broken":
		return "Bearer broken"
	case "inactive":
		return "Bearer inactive"
	default:
		return fixtureBearer
	}
}

func verifyFixture(_ context.Context, token string) (model.UserID, string, error) {
	switch token {
	case "sample":
		return testOwner, "ads:write ads:import", nil
	case "broken":
		return "broken", "ads:write ads:import", nil // exercise handler-level UUID checks
	default:
		return "", "", nil
	}
}

const authChallenge = `Bearer realm="ads-api"`

func TestWriteAuthorization(t *testing.T) {
	t.Run("permissions", testPermissions)
	t.Run("deadlines", testWriteDeadlines)
	t.Run("public", testPublicReads)
	t.Run("queries", testQueryToken)
	t.Run("ordinary_queries", testOrdinaryQueries)
	t.Run("query_upload", testQueryUpload)
	t.Run("streams", testDeniedStream)
}

func testPermissions(t *testing.T) {
	var calls int
	var granted string
	verify := func(_ context.Context, token string) (model.UserID, string, error) {
		calls++
		require.Equal(t, "sample", token)
		return testOwner, granted, nil
	}
	var dispatched []string
	router := NewRouter(verify, Usecases{
		CreateAd: func(_ context.Context, req usecase.CreateAdRequest) (domain.AdID, error) {
			require.Equal(t, domain.UserID(testOwner), req.OwnerID)
			dispatched = append(dispatched, "create")
			return 1, nil
		},
		ImportAds: func(_ context.Context, req usecase.ImportAdsRequest) ([]domain.AdID, error) {
			require.Equal(t, domain.UserID(testOwner), req.OwnerID)
			dispatched = append(dispatched, "import")
			return []domain.AdID{2}, nil
		},
		DeleteAd: func(_ context.Context, id domain.AdID, owner domain.UserID) error {
			require.Equal(t, domain.UserID(testOwner), owner)
			require.Equal(t, domain.AdID(7), id)
			dispatched = append(dispatched, "delete")
			return nil
		},
	})
	for _, grant := range []string{"ads:write", "ads:import", "ads:write ads:import", ""} {
		granted = grant
		for _, tc := range []struct {
			method, path, body, scope, action string
			status                            int
		}{
			{"POST", "/ads", zeroAd, "ads:write", "create", 201},
			{"POST", "/ads/import", `{"ads":[{}]}`, "ads:import", "import", 201},
			{"POST", "/ads/import", "{}", "ads:import", "", 201},
			{"DELETE", "/ads/7", "", "ads:write", "delete", 204},
			{"DELETE", "/ads/bad", "", "ads:write", "", 400},
			{"POST", "/ads", `{"user_id":"someone"}`, "ads:write", "", 400},
			{"POST", "/ads/import", `{"ads":[{"user_id":"someone"}]}`, "ads:import", "", 400},
		} {
			r := httptest.NewRequest(tc.method, tc.path+"?user_id=someone", strings.NewReader(tc.body))
			r.Header.Set("Authorization", fixtureBearer)
			r.Header.Set("X-User-ID", "someone")
			r.Header.Set("Cookie", "user_id=someone")
			before := calls
			dispatched = nil
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			require.Equal(t, before+1, calls)
			if !strings.Contains(grant, tc.scope) {
				require.Equal(t, 403, w.Code)
				require.Equal(t, authChallenge+`, error="insufficient_scope", scope="`+tc.scope+`"`, w.Header().Get("WWW-Authenticate"))
				require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
				require.Empty(t, w.Body.Bytes())
				require.Empty(t, dispatched)
			} else {
				require.Equal(t, tc.status, w.Code, tc.path)
				require.Empty(t, w.Header().Values("WWW-Authenticate"))
				if tc.action != "" {
					require.Equal(t, []string{tc.action}, dispatched)
				} else {
					require.Empty(t, dispatched)
				}
			}
		}
	}
}

func testWriteDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, limit := range []time.Duration{time.Minute, 500 * time.Millisecond} {
			for _, path := range []string{"/ads", "/ads/import", "/ads/1"} {
				parent, cancel := context.WithTimeout(t.Context(), limit)
				var check context.Context
				verify := func(ctx context.Context, _ string) (model.UserID, string, error) {
					check = ctx
					time.Sleep(125 * time.Millisecond)
					return testOwner, "ads:write ads:import", nil
				}
				calls := 0
				dispatch := func(ctx context.Context) {
					calls++
					require.ErrorIs(t, check.Err(), context.Canceled)
					require.NoError(t, ctx.Err())
					end, ok := ctx.Deadline()
					require.True(t, ok)
					budget := 10 * time.Second
					if path == "/ads/1" {
						budget = 2 * time.Second
					}
					require.Equal(t, min(budget, limit-125*time.Millisecond), time.Until(end))
					cancel()
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				}
				h := NewRouter(verify, Usecases{
					CreateAd: func(ctx context.Context, _ usecase.CreateAdRequest) (domain.AdID, error) {
						dispatch(ctx)
						return 0, ctx.Err()
					},
					ImportAds: func(ctx context.Context, _ usecase.ImportAdsRequest) ([]domain.AdID, error) {
						dispatch(ctx)
						return nil, ctx.Err()
					},
					DeleteAd: func(ctx context.Context, _ domain.AdID, _ domain.UserID) error { dispatch(ctx); return ctx.Err() },
				})
				method, body := "POST", zeroAd
				switch path {
				case "/ads/import":
					body = `{"ads":[{}]}`
				case "/ads/1":
					method, body = "DELETE", ""
				}
				r := httptest.NewRequestWithContext(parent, method, path, strings.NewReader(body))
				r.Header.Set("Authorization", fixtureBearer)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				cancel()
				require.Equal(t, 1, calls)
				require.Equal(t, 500, w.Code)
				require.Empty(t, w.Header().Values("Retry-After"))
			}
		}
	})
}

func testPublicReads(t *testing.T) {
	var seller bool
	calls := 0
	h := NewRouter(func(context.Context, string) (model.UserID, string, error) {
		calls++
		return "", "", errors.New("offline")
	}, Usecases{
		GetAd: func(_ context.Context, _ domain.AdID, withSeller bool) (usecase.AdDetail, error) {
			seller = withSeller
			return usecase.AdDetail{}, nil
		},
		ListAds: func(context.Context, usecase.ListAdsRequest) ([]domain.Ad, error) { return nil, nil },
	})
	for _, method := range []string{"GET", "HEAD"} {
		for _, path := range []string{"/ads", "/ads/1", "/health"} {
			for _, values := range [][]string{{"Bearer a b"}, {fixtureBearer, fixtureBearer}, {"Bearer " + strings.Repeat("z", 4097)}, {fixtureBearer}} {
				seller = false
				req := httptest.NewRequest(method, path+"?access_token=private", nil)
				req.Header["Authorization"] = values
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				require.Equal(t, 200, w.Code)
				require.Empty(t, w.Header().Values("WWW-Authenticate"))
				require.NotContains(t, w.Body.String(), "private")
				require.Equal(t, method == "GET" && path == "/ads/1", seller)
			}
		}
	}
	require.Zero(t, calls)
}

func testQueryToken(t *testing.T) {
	var got []usecase.ListAdsRequest
	h := NewRouter(func(context.Context, string) (model.UserID, string, error) {
		t.Fatal("unexpected verification")
		return "", "", nil
	},
		Usecases{ListAds: func(_ context.Context, r usecase.ListAdsRequest) ([]domain.Ad, error) {
			got = append(got, r)
			return nil, nil
		}})
	for _, path := range []string{"/ads", "//ads", "/ads/./import", "/ads/7", "/other"} {
		for _, method := range []string{"POST", "DELETE", "PUT"} {
			for _, key := range []string{"access_token", "ACCESS_TOKEN=private", "%61ccess_token=%zz", "title=a;Access_Token=private", "access_token=private&access_token=x"} {
				for _, value := range []string{"", fixtureBearer} {
					r := httptest.NewRequest(method, path+"?"+key, nil)
					if value != "" {
						r.Header.Set("Authorization", value)
					}
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					require.Equal(t, 400, w.Code)
					require.Equal(t, http.Header{"Cache-Control": {"no-store"}, http.CanonicalHeaderKey("WWW-Authenticate"): {authChallenge + `, error="invalid_request"`}}, w.Header())
					require.Empty(t, w.Body.Bytes())
				}
			}
		}
	}
	for _, tc := range []struct{ raw, clean string }{
		{"access_token=private", ""},
		{"min_price_cents=1;access_token=private&max_price_cents=2", "&max_price_cents=2"},
		{"max_price_cents=2&access_token=private;min_price_cents=1", "max_price_cents=2&"},
		{"title=access_token&&aCcess%5ftoken=private&title=a%3Bb", "title=access_token&&&title=a%3Bb"},
		{"title=blue%3Bbike&access_token=%zz&other=%zz", "title=blue%3Bbike&&other=%zz"},
		{"%2561ccess_token=literal&title=ok", "%2561ccess_token=literal&title=ok"},
		{"access_token=private&" + strings.Repeat("&", 9999) + "title=hidden", strings.Repeat("&", 10000) + "title=hidden"},
	} {
		for _, method := range []string{"GET", "HEAD"} {
			for _, path := range []string{"/ads", "//ads"} {
				r := httptest.NewRequest(method, path+"?"+tc.raw, nil)
				q := r.URL.Query()
				q.Del("access_token")
				q.Del("aCcess_token")
				clean := withoutQueryToken(r)
				require.Equal(t, tc.clean, clean.URL.RawQuery)
				require.Equal(t, q, clean.URL.Query())
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if path == "//ads" {
					require.Equal(t, 307, w.Code)
					dest := "/ads"
					if tc.clean != "" {
						dest += "?" + tc.clean
					}
					require.Equal(t, dest, w.Header().Get("Location"))
					require.NotContains(t, w.Body.String(), "private")
					w = httptest.NewRecorder()
					h.ServeHTTP(w, httptest.NewRequest(method, dest, nil))
				}
				require.Equal(t, 200, w.Code)
				require.NotContains(t, fmt.Sprint(w.Header())+w.Body.String(), "private")
				require.Len(t, got, 1)
				require.Equal(t, q.Get("title"), got[0].Title)
				require.Zero(t, got[0].MinPriceCents)
				if q.Get("max_price_cents") == "2" {
					require.EqualValues(t, 2, got[0].MaxPriceCents)
				}
				got = nil
			}
		}
	}
}

func testOrdinaryQueries(t *testing.T) {
	for _, method := range []string{"GET", "HEAD"} {
		for _, raw := range []string{"", "?title=bike&min_price_cents=1", "?title=blue%20bike", "?title=a&title=b"} {
			r := httptest.NewRequest(method, "/ads"+raw, nil)
			u := r.URL
			allocs := testing.AllocsPerRun(100, func() {
				if withoutQueryToken(r) != r {
					t.Fatal("copied ordinary request")
				}
			})
			require.Zero(t, allocs)
			require.Same(t, u, r.URL)
			require.Equal(t, "/ads"+raw, r.RequestURI)
			require.Equal(t, "/ads"+raw, u.RequestURI())
		}
		for _, uri := range []string{"/ads?access_token=private", "http://example.test/ads?access_token=private", ""} {
			r := httptest.NewRequest(method, "/ads?access_token=private", nil)
			r.RequestURI = uri
			r.URL.ForceQuery = true
			clean := withoutQueryToken(r)
			require.NotSame(t, r, clean)
			require.NotSame(t, r.URL, clean.URL)
			require.False(t, clean.URL.ForceQuery)
			require.Empty(t, clean.URL.RawQuery)
			require.Equal(t, strings.TrimSuffix(uri, "?access_token=private"), clean.RequestURI)
			require.Equal(t, uri, r.RequestURI)
			require.Equal(t, "access_token=private", r.URL.RawQuery)
		}
	}
}

func testQueryUpload(t *testing.T) {
	var calls atomic.Int32
	h := NewRouter(func(context.Context, string) (model.UserID, string, error) {
		calls.Add(1)
		return testOwner, "ads:write", nil
	},
		Usecases{CreateAd: func(context.Context, usecase.CreateAdRequest) (domain.AdID, error) { calls.Add(1); return 1, nil }})
	s := httptest.NewServer(h)
	defer s.Close()
	for _, path := range []string{"/ads", "//ads"} {
		for _, upload := range []struct{ header, part string }{
			{"Content-Length: 42", "{"}, {"Transfer-Encoding: chunked", "3\r\n{"}, {"Content-Length: 42\r\nExpect: 100-continue", ""},
		} {
			headers := incompleteRequest(t, s.URL, "POST "+path+"?access_token=private", upload.header+"\r\nAuthorization: "+fixtureBearer, upload.part, 400)
			require.Equal(t, "no-store", headers.Get("Cache-Control"))
			require.Equal(t, authChallenge+`, error="invalid_request"`, headers.Get("WWW-Authenticate"))
			require.Empty(t, headers.Values("Location"))
			require.NotContains(t, fmt.Sprint(headers), "private")
		}
	}
	for _, target := range []string{"POST //ads", "DELETE //ads/1"} {
		h, b := closedResponse(t, s.URL, "HTTP/1.0", target+"?access_token=private", "Connection: keep-alive\r\nAuthorization: "+fixtureBearer, "", 400)
		require.Empty(t, b)
		for _, name := range []string{"Location", "WWW-Authenticate", "Cache-Control"} {
			require.Empty(t, h.Values(name))
		}
	}
	require.Zero(t, calls.Load())
}

func testDeniedStream(t *testing.T) {
	h := NewRouter(verifyFixture, Usecases{})
	for _, h2 := range []bool{false, true} {
		peers := make(chan string, 4)
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			peers <- r.RemoteAddr
			h.ServeHTTP(w, r)
		}))
		s.EnableHTTP2 = h2
		if !h2 {
			s.Start()
			for _, header := range []string{"Content-Length: 42", "Transfer-Encoding: chunked", "Content-Length: 42\r\nExpect: 100-continue"} {
				headers := incompleteRequest(t, s.URL, "POST /ads/import", header+"\r\nAuthorization: Bearer inactive", "", 401)
				require.Equal(t, authChallenge+`, error="invalid_token"`, headers.Get("WWW-Authenticate"))
			}
			s.Close()
			continue
		}
		s.StartTLS()
		defer s.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		reader, writer := io.Pipe()
		defer writer.Close()
		r, err := http.NewRequestWithContext(ctx, "POST", s.URL+"/ads", reader)
		require.NoError(t, err)
		r.Header.Set("Authorization", "Bearer inactive")
		resp, err := s.Client().Do(r)
		require.NoError(t, err)
		require.Equal(t, 2, resp.ProtoMajor)
		require.Equal(t, 401, resp.StatusCode)
		require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
		require.Empty(t, resp.Header.Values("Connection"))
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Empty(t, data)
		resp.Body.Close()
		writer.Close()
		req, err := http.NewRequestWithContext(ctx, "GET", s.URL+"/health", nil)
		require.NoError(t, err)
		next, err := s.Client().Do(req)
		require.NoError(t, err)
		next.Body.Close()
		require.Equal(t, 200, next.StatusCode)
		require.Equal(t, <-peers, <-peers)
	}
}
