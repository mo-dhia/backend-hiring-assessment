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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

// The peer neither finishes the upload nor closes its write side. Read to
// EOF so an interim 100, stray HEAD bytes or an unclosed socket are visible.
func incompleteRequest(t *testing.T, server, target, headers, body string, want int) http.Header {
	t.Helper()
	u, err := url.Parse(server)
	require.NoError(t, err)
	c, err := net.DialTimeout("tcp", u.Host, time.Second)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(c, "%s HTTP/1.1\r\nHost: %s\r\n%s\r\n\r\n%s", target, u.Host, headers, body)
	require.NoError(t, err)
	wire, err := io.ReadAll(c)
	require.NoError(t, err, "waiting for response and closure: %s %q", target, wire)
	method, _, _ := strings.Cut(target, " ")
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), &http.Request{Method: method})
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, want, resp.StatusCode, target)
	require.True(t, resp.Close, target)
	if method == "HEAD" || want != 200 {
		_, rest, ok := bytes.Cut(wire, []byte("\r\n\r\n"))
		require.True(t, ok)
		require.Empty(t, rest, target)
	}
	return resp.Header
}

func TestEarlyWriteRejection(t *testing.T) {
	router := NewRouter(Usecases{
		GetAd:    func(context.Context, domain.AdID) (usecase.AdDetail, error) { return usecase.AdDetail{}, nil },
		ListAds:  func(context.Context, usecase.ListAdsRequest) ([]domain.Ad, error) { return nil, nil },
		DeleteAd: func(context.Context, domain.AdID, domain.UserID) error { return nil },
	})
	s := httptest.NewServer(router)
	defer s.Close()
	for _, tc := range []struct{ header, part string }{
		{"Content-Length: 42", "{"},
		{"Transfer-Encoding: chunked", "2a\r\n{"},
		{"Content-Length: 42\r\nExpect: 100-continue", ""},
	} {
		for _, target := range []string{"POST /ads", "POST /ads/import", "DELETE /ads/1"} {
			for _, auth := range []string{"", "\r\nAuthorization:  \t"} {
				incompleteRequest(t, s.URL, target, tc.header+auth, tc.part, 401)
			}
		}
	}
	for _, target := range []string{"GET /ads", "HEAD /ads", "GET /ads/1", "HEAD /ads/1", "GET /health", "HEAD /health", "DELETE /ads/1"} {
		code := 200
		if strings.HasPrefix(target, "DELETE") {
			code = 204
		}
		for _, tc := range []struct{ header, part string }{
			{"Content-Length: 42", "{"}, {"Transfer-Encoding: chunked", "2a\r\n{"}, {"Transfer-Encoding: chunked", "0\r\n\r\n"},
		} {
			incompleteRequest(t, s.URL, target, tc.header+"\r\nAuthorization: sample", tc.part, code)
		}
	}
	t.Run("ordinary requests share one connection", func(t *testing.T) {
		c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
		require.NoError(t, err)
		defer c.Close()
		require.NoError(t, c.SetDeadline(time.Now().Add(2*time.Second)))
		rd := bufio.NewReader(c)
		for _, tc := range []struct {
			target, auth string
			code         int
		}{
			{"POST /ads", "", 401}, {"POST /ads/import", "", 401}, {"GET /ads", "", 200}, {"HEAD /ads/1", "", 200}, {"DELETE /ads/1", "\r\nAuthorization: sample", 204}, {"GET /health", "", 200},
		} {
			_, err = fmt.Fprintf(c, "%s HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0%s\r\n\r\n", tc.target, tc.auth)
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
