package auth

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issuer = "https://issuer.example"

func testConfig(endpoint string) Config {
	return Config{Endpoint: endpoint, Issuer: issuer, ClientID: "client:id", ClientSecret: "a+b&= c"}
}

func TestVerifierConfig(t *testing.T) {
	c, err := NewClient(Config{}, nil)
	require.NoError(t, err)
	require.Nil(t, c)

	const endpoint = "https://issuer.example/check"
	for _, raw := range []string{endpoint, "https://127.0.0.1:1/token", "https://[::1]:65535/token"} {
		c, err := NewClient(testConfig(raw), nil)
		require.NoError(t, err)
		require.NotNil(t, c)
	}
	bad := func(cfg Config) {
		t.Helper()
		c, err := NewClient(cfg, nil)
		require.Nil(t, c)
		require.EqualError(t, err, "configure the ads HTTPS issuer, introspection URL and client credentials together")
	}
	for _, value := range []string{"", " \t ", "value\n", "bad\x00value"} {
		cfg := testConfig(endpoint)
		cfg.ClientSecret = value
		bad(cfg)
		cfg = testConfig(endpoint)
		cfg.ClientID = value
		bad(cfg)
	}
	for _, raw := range []string{
		"", "http://issuer.example", "HTTPS://issuer.example", "https:/check", "https://:443",
		"https://name:pass@issuer.example", endpoint + "?", endpoint + "#part", endpoint + "?k=v",
		endpoint + " ", endpoint + "\n", endpoint + "\\name", "https://host:0", "https://host:65536",
		"https://host:-1", "https://host:", "https://host:bad", "https://host:80:90",
		"https://::1", "https://[host]", "https://[::1%25eth0]", "https://issuer..example",
	} {
		bad(testConfig(raw))
		cfg := testConfig(endpoint)
		cfg.Issuer = raw
		bad(cfg)
	}
}

func grant() string {
	return grantUntil(time.Now().Unix() + 60)
}

func grantUntil(expiry int64) string {
	return fmt.Sprintf(`{"active":true,"aud":"ads-api","iss":%q,"sub":%q,"exp":%d,"token_type":"bearer","scope":"ads:write"}`,
		issuer, owner, expiry)
}

func testClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	c, err := NewClient(testConfig(srv.URL+"/verify"), roots)
	require.NoError(t, err)
	return c
}

func allow(t *testing.T, c *Client, token string) {
	t.Helper()
	id, scope, err := c.Introspect(t.Context(), token)
	require.NoError(t, err)
	require.Equal(t, owner, id.String())
	require.Equal(t, "ads:write", scope)
}

func deny(t *testing.T, c *Client, token string, want error) {
	t.Helper()
	id, scope, err := c.Introspect(t.Context(), token)
	require.Empty(t, id)
	require.Empty(t, scope)
	// Equality also rules out wrapped errors carrying provider data.
	require.ErrorIs(t, err, want)
	require.Equal(t, want, err)
}

func TestIntrospectHTTPS(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { assert.Same(t, original, http.DefaultTransport) })
	t.Run("fresh_verdict", testFreshVerdict)
	t.Run("response_privacy", testResponsePrivacy)
	t.Run("response_framing", testResponseFraming)
	t.Run("header_limit", testHeaderLimit)
	t.Run("body_limit", testBodyLimit)
	t.Run("parameters", testParameters)
	t.Run("trust", testTrust)
	t.Run("failures", testFailures)
}

type inspectRequest func(*http.Request) (*http.Response, error)

func (f inspectRequest) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func testFreshVerdict(t *testing.T) {
	var requests atomic.Int32
	var remote atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "HTTP/1.1", r.Proto)
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/verify", r.RequestURI)
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		assert.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
		assert.Empty(t, r.Header.Values("Cookie"))
		assert.Empty(t, r.Header.Values("Accept-Encoding"))
		assert.Empty(t, r.Header.Values("Idempotency-Key"))
		id, secret, ok := r.BasicAuth()
		assert.True(t, ok)
		assert.Equal(t, "client%3Aid", id)
		assert.Equal(t, "a%2Bb%26%3D+c", secret)
		assert.NoError(t, r.ParseForm())
		assert.Equal(t, url.Values{"token": {"a+/=="}, "token_type_hint": {"access_token"}}, r.PostForm)
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		http.SetCookie(w, &http.Cookie{Name: "sample", Value: "ignored", Secure: true})
		if requests.Add(1) == 1 {
			remote.Store(r.RemoteAddr)
			fmt.Fprint(w, grant())
			return
		}
		assert.NotEqual(t, remote.Load(), r.RemoteAddr)
		fmt.Fprint(w, `{"active":false}`)
	}))
	defer srv.Close()
	c := testClient(t, srv)
	tr := c.http.Transport.(*http.Transport)
	require.NotNil(t, tr)
	require.NotSame(t, http.DefaultTransport, tr)
	require.Nil(t, tr.Proxy)
	require.Nil(t, c.http.Jar)
	require.True(t, tr.DisableCompression)
	require.NotNil(t, tr.Protocols)
	require.True(t, tr.Protocols.HTTP1())
	require.False(t, tr.Protocols.HTTP2())
	require.NotNil(t, tr.DialContext)
	require.Equal(t, time.Second, tr.TLSHandshakeTimeout)
	require.Equal(t, 16, tr.MaxConnsPerHost)
	c.http.Transport = inspectRequest(func(req *http.Request) (*http.Response, error) {
		assert.Nil(t, req.GetBody)
		deadline, ok := req.Context().Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), time.Second)
		return tr.RoundTrip(req)
	})
	allow(t, c, "a+/==")
	deny(t, c, "a+/==", nil)
	require.EqualValues(t, 2, requests.Load())
}

func testTrust(t *testing.T) {
	start := func(v uint16) *httptest.Server {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, grant())
		}))
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.TLS = &tls.Config{MinVersion: v, MaxVersion: v}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}
	srv := start(tls.VersionTLS12)
	allow(t, testClient(t, srv), "valid")
	c, err := NewClient(testConfig(srv.URL), x509.NewCertPool())
	require.NoError(t, err)
	deny(t, c, "no-root", ErrUnavailable)
	c = testClient(t, srv)
	c.http.Transport.(*http.Transport).TLSClientConfig.ServerName = "wrong.invalid"
	deny(t, c, "wrong-name", ErrUnavailable)
	deny(t, testClient(t, start(tls.VersionTLS11)), "old-tls", ErrUnavailable)
}

func testFailures(t *testing.T) {
	var redirects, lost atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/verify" {
			redirects.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.PostFormValue("token") {
		case "redirect":
			http.Redirect(w, r, "/other", http.StatusSeeOther)
			return
		case "lost":
			lost.Add(1)
			conn, _, err := http.NewResponseController(w).Hijack()
			if assert.NoError(t, err) {
				conn.Close()
			}
			return
		case "bad-client":
			http.Error(w, "private issuer details", http.StatusUnauthorized)
			return
		case "non-200":
			w.WriteHeader(http.StatusCreated)
		case "type":
			w.Header().Set("Content-Type", "text/html")
		case "duplicate":
			w.Header().Add("Content-Type", "application/json")
		case "malformed":
			w.Header().Set("Content-Type", "application/json; charset")
		case "extended":
			w.Header().Set("Content-Type", "application/json; charset*=broken")
		case "missing":
			w.Header()["Content-Type"] = nil
		case "charset":
			w.Header().Set("Content-Type", "application/json; charset=utf-16")
		case "encoded":
			w.Header().Set("Content-Encoding", "identity")
		case "scope":
			fmt.Fprint(w, `{"active":true,"scope":["private"]}`)
			return
		case "invalid":
			fmt.Fprint(w, "private invalid JSON")
			return
		case "interrupted", "stalled":
			w.Header().Set("Content-Length", "100")
			fmt.Fprint(w, `{"active":`)
			assert.NoError(t, http.NewResponseController(w).Flush())
			if r.PostFormValue("token") == "stalled" {
				select {
				case <-r.Context().Done():
				case <-time.After(4 * time.Second):
					t.Error("client left a stalled response open")
				}
			}
			return
		}
		fmt.Fprint(w, grant())
	}))
	defer srv.Close()
	c := testClient(t, srv)
	t.Run("redirect", func(t *testing.T) {
		deny(t, c, "redirect", ErrUnavailable)
		require.Zero(t, redirects.Load())
	})
	t.Run("lost", func(t *testing.T) {
		deny(t, c, "lost", ErrUnavailable)
		require.EqualValues(t, 1, lost.Load())
	})
	for _, token := range []string{"bad-client", "non-200", "interrupted", "stalled"} {
		t.Run(token, func(t *testing.T) { deny(t, c, token, ErrUnavailable) })
	}
	for _, token := range []string{"type", "duplicate", "malformed", "extended", "missing", "charset", "encoded", "scope", "invalid"} {
		t.Run(token, func(t *testing.T) { deny(t, c, token, ErrInvalidResponse) })
	}
	allow(t, c, "recovered")
}
