package http

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
)

// The peer neither finishes the upload nor closes its write side. Read to
// EOF so an interim 100, stray HEAD bytes or an unclosed socket are visible.
func incompleteRequest(t *testing.T, server, target, headers, body string, want int) http.Header {
	t.Helper()
	h, b := closedResponse(t, server, "HTTP/1.1", target, headers, body, want)
	if want != 200 {
		require.Empty(t, b, target)
	}
	return h
}

func closedResponse(t *testing.T, server, version, target, headers, body string, want int) (http.Header, []byte) {
	t.Helper()
	u, err := url.Parse(server)
	require.NoError(t, err)
	c, err := net.DialTimeout("tcp", u.Host, time.Second)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(c, "%s %s\r\nHost: %s\r\n%s\r\n\r\n%s", target, version, u.Host, headers, body)
	require.NoError(t, err)
	wire, err := io.ReadAll(c)
	require.NoError(t, err, "waiting for response and closure: %s %q", target, wire)
	method, _, _ := strings.Cut(target, " ")
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), &http.Request{Method: method})
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, want, resp.StatusCode, target)
	require.True(t, resp.Close, target)
	if version == "HTTP/1.0" {
		require.Contains(t, string(wire), "\r\nConnection: close\r\n", target)
	}
	if method == "HEAD" || (want >= 400 && resp.ContentLength == 0) {
		_, rest, ok := bytes.Cut(wire, []byte("\r\n\r\n"))
		require.True(t, ok)
		require.Empty(t, rest, target)
	}
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.Header, data
}

func TestEarlyWriteRejection(t *testing.T) {
	var writes, verifications atomic.Int32
	verify := func(ctx context.Context, token string) (model.UserID, string, error) {
		verifications.Add(1)
		return verifyFixture(ctx, token)
	}
	router := NewRouter(verify, Usecases{
		GetAd:    func(context.Context, domain.AdID, bool) (usecase.AdDetail, error) { return usecase.AdDetail{}, nil },
		ListAds:  func(context.Context, usecase.ListAdsRequest) ([]domain.Ad, error) { return nil, nil },
		DeleteAd: func(context.Context, domain.AdID, domain.UserID) error { writes.Add(1); return nil },
		CreateAd: func(context.Context, usecase.CreateAdRequest) (domain.AdID, error) { writes.Add(1); return 1, nil },
		ImportAds: func(context.Context, usecase.ImportAdsRequest) ([]domain.AdID, error) {
			writes.Add(1)
			return []domain.AdID{42}, nil
		},
	})
	s := httptest.NewServer(router)
	defer s.Close()
	for _, target := range []string{"POST /ads", "POST /ads/import"} {
		for _, expect := range []string{"", "\r\nExpect: 100-continue"} {
			incompleteRequest(t, s.URL, target, "Content-Length: 1048577\r\nAuthorization: "+fixtureBearer+expect, "", 413)
		}
	}
	// With space available, reject the key before inspecting the body size.
	incompleteRequest(t, s.URL, "POST /ads/import", "Content-Length: 1048577\r\nExpect: 100-continue\r\nAuthorization: "+fixtureBearer+"\r\nIdempotency-Key: a/b", "", 400)
	for _, tc := range unfinishedUploads {
		incompleteRequest(t, s.URL, "POST /ads/import", tc.header+"\r\nAuthorization: "+fixtureBearer+"\r\nIdempotency-Key: a/b", tc.part, 400)
		for _, target := range []string{"POST /ads", "POST /ads/import", "DELETE /ads/1"} {
			for _, auth := range []string{"", "\r\nAuthorization:  \t"} {
				incompleteRequest(t, s.URL, target, tc.header+auth, tc.part, 401)
			}
		}
	}
	for _, target := range []string{"GET /ads", "HEAD /ads", "GET /ads/1", "HEAD /ads/1", "GET /health", "HEAD /health", "DELETE /ads/1"} {
		code := 200
		if strings.HasPrefix(target, "DELETE") {
			code = 400
		}
		for _, tc := range []struct{ header, part string }{
			{"Content-Length: 42", "{"},
			{"Content-Length: 42\r\nExpect: 100-continue", ""},
			{"Transfer-Encoding: chunked", "2a\r\n{"},
			{"Transfer-Encoding: chunked", "0\r\n\r\n"},
		} {
			incompleteRequest(t, s.URL, target, tc.header+"\r\nAuthorization: Bearer sample", tc.part, code)
		}
	}
	require.Zero(t, writes.Load())
	t.Run("http10_posts", func(t *testing.T) {
		before := verifications.Load()
		for _, tc := range []struct{ path, body string }{{"/ads", zeroAd}, {"/ads/import", `{"ads":[{}]}`}} {
			target := "POST " + tc.path
			for _, h := range []string{"", "\r\nTransfer-Encoding: chunked"} {
				headers := fmt.Sprintf("Authorization: %s\r\nContent-Length: %d%s", fixtureBearer, len(tc.body), h)
				legacyRejection(t, s.URL, target, headers, tc.body)
			}
			legacyRejection(t, s.URL, target, "Content-Length: 42\r\nAuthorization: "+fixtureBearer, "{")
			legacyRejection(t, s.URL, target, "Content-Length: 0", "")
		}
		// The protocol refusal must take precedence over 307, 404 and 405.
		for _, target := range []string{"POST //ads", "POST /other", "POST /health"} {
			legacyRejection(t, s.URL, target, "Content-Length: 42\r\nAuthorization: "+fixtureBearer, "{")
		}
		require.Zero(t, writes.Load())
		require.Equal(t, before, verifications.Load())
	})
	t.Run("http10_reads", func(t *testing.T) {
		before := verifications.Load()
		for _, target := range []string{"GET /ads", "HEAD /ads", "GET /ads/1", "HEAD /ads/1", "GET /health", "HEAD /health"} {
			for _, extra := range []string{"", "\r\nTransfer-Encoding: chunked", "\r\nContent-Length: 42"} {
				part := ""
				if strings.Contains(extra, "Content-Length") {
					part = "{"
				}
				h, b := closedResponse(t, s.URL, "HTTP/1.0", target, "Connection: keep-alive\r\nAuthorization: "+fixtureBearer+extra, part, 200)
				switch target {
				case "GET /ads":
					require.JSONEq(t, `{"ads":[]}`, string(b))
				case "GET /ads/1":
					require.Equal(t, "application/json", h.Get("Content-Type"))
					require.Contains(t, string(b), `"username":null`)
				default:
					require.Empty(t, b)
				}
			}
		}
		h, b := closedResponse(t, s.URL, "HTTP/1.0", "PUT /ads", "Connection: keep-alive\r\nAuthorization: "+fixtureBearer, "", 405)
		require.Equal(t, "GET, HEAD, POST", h.Get("Allow"))
		require.Equal(t, "Method Not Allowed\n", string(b))
		require.Equal(t, before, verifications.Load())
	})
	t.Run("routing", func(t *testing.T) {
		before := verifications.Load()
		for _, tc := range []struct {
			target                string
			status                int
			location, allow, text string
		}{
			{"POST //ads?ref=one", 307, "/ads?ref=one", "", ""},
			{"POST /ads/./import", 307, "/ads/import", "", ""},
			{"POST /other", 404, "", "", "404 page not found\n"},
			{"POST /health", 405, "", "GET, HEAD", "Method Not Allowed\n"},
			{"PUT /ads", 405, "", "GET, HEAD, POST", "Method Not Allowed\n"},
		} {
			for _, upload := range unfinishedUploads {
				h, b := closedResponse(t, s.URL, "HTTP/1.1", tc.target, upload.header+"\r\nAuthorization: "+fixtureBearer, upload.part, tc.status)
				require.Equal(t, tc.location, h.Get("Location"))
				require.Equal(t, tc.allow, h.Get("Allow"))
				require.Equal(t, tc.text, string(b))
				if tc.text != "" {
					require.Equal(t, "text/plain; charset=utf-8", h.Get("Content-Type"))
				}
			}
		}
		require.Zero(t, writes.Load())
		require.Equal(t, before, verifications.Load())
		successfulUploads(t, s.Listener.Addr().String())
		require.Equal(t, before+3, verifications.Load())
		require.Equal(t, int32(3), writes.Load())
	})
	t.Run("lengths", func(t *testing.T) {
		before := writes.Load()
		h, b := closedResponse(t, s.URL, "HTTP/1.1", "DELETE /ads/1", "Content-Length: 0\r\nContent-Length: 1\r\nAuthorization: "+fixtureBearer, "", 400)
		require.Contains(t, string(b), "Bad Request")
		require.Empty(t, h.Values("WWW-Authenticate"))
		require.Equal(t, before, writes.Load())
		c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
		require.NoError(t, err)
		defer c.Close()
		require.NoError(t, c.SetDeadline(time.Now().Add(2*time.Second)))
		rd := bufio.NewReader(c)
		for _, tc := range []struct {
			target, headers string
			code            int
		}{
			{"POST /ads", "\r\nContent-Length: 0", 401},
			{"POST /ads/import", "\r\nContent-Length: 0", 401},
			{"GET /ads", "\r\nContent-Length: 0", 200},
			{"HEAD /ads/1", "\r\nContent-Length: 0", 200},
			{"DELETE /ads/1", "\r\nAuthorization: Bearer sample", 204},
			{"DELETE /ads/1", "\r\nAuthorization: Bearer sample\r\nContent-Length: 0", 204},
			{"DELETE /ads/1", "\r\nAuthorization: Bearer sample\r\nContent-Length: 0\r\nContent-Length: 0", 204},
			{"GET /health", "\r\nContent-Length: 0", 200},
		} {
			_, err = fmt.Fprintf(c, "%s HTTP/1.1\r\nHost: localhost%s\r\n\r\n", tc.target, tc.headers)
			require.NoError(t, err)
			m, _, _ := strings.Cut(tc.target, " ")
			resp, err := http.ReadResponse(rd, &http.Request{Method: m})
			require.NoError(t, err)
			require.Equal(t, tc.code, resp.StatusCode)
			require.False(t, resp.Close)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
		}
		require.Equal(t, before+3, writes.Load())
	})
	for _, method := range []string{"POST", "GET", "DELETE"} {
		r := httptest.NewRequest(method, "/ads/1", strings.NewReader("x"))
		if method == "POST" {
			r.URL.Path = "/ads"
		}
		r.ProtoMajor = 2
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		require.Empty(t, w.Header().Values("Connection"))
	}
}

var unfinishedUploads = []struct{ header, part string }{
	{"Content-Length: 42", "{"},
	{"Transfer-Encoding: chunked", "2a\r\n{"},
	{"Content-Length: 42\r\nExpect: 100-continue", ""},
}

func legacyRejection(t *testing.T, server, target, headers, body string) {
	t.Helper()
	h, b := closedResponse(t, server, "HTTP/1.0", target, "Connection: keep-alive\r\n"+headers, body, 400)
	require.Empty(t, b)
	for _, key := range []string{"Location", "WWW-Authenticate", "Retry-After", "Cache-Control"} {
		require.Empty(t, h.Values(key))
	}
}

func successfulUploads(t *testing.T, addr string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(2*time.Second)))
	rd := bufio.NewReader(c)
	for _, path := range []string{"/ads", "/ads/import", "/ads/%69mport"} {
		body := zeroAd
		if path != "/ads" {
			body = `{"ads":[{}]}`
		}
		_, err = fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: %s\r\nContent-Length: %d\r\n\r\n%s", path, fixtureBearer, len(body), body)
		require.NoError(t, err)
		resp, err := http.ReadResponse(rd, nil)
		require.NoError(t, err)
		require.Equal(t, 201, resp.StatusCode)
		require.False(t, resp.Close)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}
}

// Hold a successful EOF until the handler deadline has fired. Only the
// virtual clock advances, so the test covers the boundary without real sleeps.
type delayedEOF struct{ io.ReadCloser }

func (b delayedEOF) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		time.Sleep(writeBudget)
		synctest.Wait()
	}
	return n, err
}

func TestImportUploadDeadline(t *testing.T) {
	require.Equal(t, 10*time.Second, writeBudget)
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		h := newImportHandler(func(context.Context, usecase.ImportAdsRequest) ([]domain.AdID, error) {
			calls++
			return nil, nil
		})
		handler := middleware.RequireAuth(verifyFixture, realm, "ads:import")(http.HandlerFunc(h.serve))
		for _, tc := range []struct {
			body   string
			status int
			retry  string
		}{
			{`{"ads":[{}]}`, 503, "1"},
			{`{"ads":[`, 400, ""},
		} {
			r := httptest.NewRequest("POST", "/ads/import", strings.NewReader(tc.body))
			r.Header.Set("Authorization", fixtureBearer)
			r.Body = delayedEOF{r.Body}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code, "completed upload %s", tc.body)
			require.Equal(t, tc.retry, w.Header().Get("Retry-After"))
			require.Empty(t, w.Body.Bytes())
			require.Empty(t, w.Header().Values("Connection"))
			require.Zero(t, calls)
			require.Empty(t, h.uploads)
			require.Empty(t, h.writes)
		}
	})
	var calls atomic.Int32
	h := NewRouter(verifyFixture, Usecases{ImportAds: func(context.Context, usecase.ImportAdsRequest) ([]domain.AdID, error) {
		calls.Add(1)
		return []domain.AdID{42}, nil
	}, CreateAd: func(ctx context.Context, req usecase.CreateAdRequest) (domain.AdID, error) {
		calls.Add(1)
		return 42, nil
	}})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 150*time.Millisecond)
		defer cancel()
		h.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer s.Close()
	for _, path := range []string{"/ads", "/ads/import"} {
		for _, owner := range []string{fixtureBearer, "Bearer broken"} {
			incompleteRequest(t, s.URL, "POST "+path, "Content-Length: 42\r\nAuthorization: "+owner, "!", 408)
		}
		incompleteRequest(t, s.URL, "POST "+path, "Authorization: "+fixtureBearer+"\r\nTransfer-Encoding: chunked", "3\r\n{", 408)
		incompleteRequest(t, s.URL, "POST "+path, "Authorization: "+fixtureBearer+"\r\nTransfer-Encoding: chunked", "100002\r\n"+strings.Repeat("x", 1<<20+1), 413)
	}
	require.Zero(t, calls.Load())
	// A completed upload must clear the earlier socket deadline. Keep the
	// connection idle past that deadline, then use it again.
	c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
	rd := bufio.NewReader(c)
	for _, path := range []string{"/ads", "/ads/import", "/ads"} {
		b := zeroAd
		if path == "/ads/import" {
			b = `{"ads":[{}]}`
		}
		_, err = fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: %s\r\nContent-Length: %d\r\n\r\n%s", path, fixtureBearer, len(b), b)
		require.NoError(t, err)
		resp, err := http.ReadResponse(rd, nil)
		require.NoError(t, err)
		require.Equal(t, 201, resp.StatusCode)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		time.Sleep(200 * time.Millisecond)
	}
	require.Equal(t, int32(3), calls.Load())
}
