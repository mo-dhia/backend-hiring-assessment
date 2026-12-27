package main

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/auth"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
)

// Storage fixtures need to exercise alternate UUID spellings and invalid
// bytes below the issuer boundary. Never install this verifier in the service.
func fixtureHeader(owner string) string {
	if strings.TrimSpace(owner) == "" {
		return owner
	}
	return "Bearer " + base64.RawURLEncoding.EncodeToString([]byte(strings.TrimSpace(owner)))
}

func fixtureIdentity(_ context.Context, token string) (model.UserID, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	return model.UserID(b), "ads:write ads:import", err
}

func clearAuthEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"ADS_AUTH_ISSUER", "ADS_AUTH_INTROSPECTION_URL", "ADS_AUTH_CLIENT_ID", "ADS_AUTH_CLIENT_SECRET", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		t.Setenv(name, "")
	}
}

// TLS fixture shared by the router and real-process tests. Requests are
// counted after reading the form, before issuing or pausing a verdict.
type testIssuer struct {
	server   *httptest.Server
	cfg      auth.Config
	calls    atomic.Int32
	revoked  atomic.Bool
	pause    atomic.Pointer[verdictBarrier]
	answered chan time.Time
}
type verdictBarrier struct {
	entered  chan string
	canceled chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (b *verdictBarrier) resume() { b.once.Do(func() { close(b.release) }) }
func (s *testIssuer) hold(t *testing.T) *verdictBarrier {
	b := &verdictBarrier{entered: make(chan string, 32), canceled: make(chan struct{}, 32), release: make(chan struct{})}
	t.Cleanup(b.resume)
	s.pause.Store(b)
	return b
}

func newTestIssuer(t *testing.T, owner string) *testIssuer {
	t.Helper()
	s := &testIssuer{answered: make(chan time.Time, 128), cfg: auth.Config{
		Issuer: "https://issuer.invalid", ClientID: "fixture-client", ClientSecret: "fixture-private",
	}}
	s.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, secret, ok := r.BasicAuth()
		if !ok || user != s.cfg.ClientID || secret != s.cfg.ClientSecret || r.Method != "POST" || r.URL.Path != "/check" || r.PostFormValue("token_type_hint") != "access_token" {
			t.Error("unexpected issuer request")
			w.WriteHeader(400)
			return
		}
		s.calls.Add(1)
		token := r.PostFormValue("token")
		if b := s.pause.Load(); b != nil {
			b.entered <- token
			select {
			case <-b.release:
			case <-r.Context().Done():
				b.canceled <- struct{}{}
				// A late answer must not be sufficient for dispatch.
				select {
				case <-b.release:
				case <-time.After(5 * time.Second):
					t.Error("late issuer release timed out")
				}
			case <-time.After(5 * time.Second):
				t.Error("issuer fixture was not released")
			}
		}
		grant := map[string]any{"active": true, "sub": owner, "iss": s.cfg.Issuer, "aud": "ads-api", "exp": time.Now().Unix() + 60, "token_type": "Bearer", "scope": "ads:write ads:import"}
		switch token {
		case "current":
			if s.revoked.Load() {
				grant["active"] = false
			}
		case "renewed":
		case "other":
			grant["sub"] = otherOwner
		case "manual":
			grant["scope"] = "ads:write"
		case "importer":
			grant["scope"] = "ads:import"
		case "bad.scope":
			grant["scope"] = []string{"issuer-private"}
		case "bad.type":
			grant["sub"] = 123
		case "bad.subject":
			grant["sub"] = "not-a-uuid"
		case "missing":
			delete(grant, "sub")
		case "unavailable":
			w.WriteHeader(503)
			return
		default:
			grant["active"] = false
		}
		w.Header().Set("Content-Type", "application/json")
		s.answered <- time.Now()
		_ = json.NewEncoder(w).Encode(grant)
	}))
	s.cfg.Endpoint = s.server.URL + "/check"
	t.Cleanup(s.server.Close)
	return s
}
func (s *testIssuer) client(t *testing.T) *auth.Client {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(s.server.Certificate())
	c, err := auth.NewClient(s.cfg, roots)
	require.NoError(t, err)
	return c
}

func TestAuthConfig(t *testing.T) {
	clearAuthEnv(t)
	require.Empty(t, Load().Auth)
	t.Run("disabled_precedence", func(t *testing.T) {
		logs := make(receiptLog, 8)
		client, err := auth.NewClient(Load().Auth, nil)
		require.NoError(t, err)
		require.Nil(t, client)
		verify := tokenVerifier(client, slog.New(slog.NewJSONHandler(logs, nil)))
		require.Nil(t, verify)
		h := Config{}.router(verify, nil)
		require.Equal(t, "ad writes disabled until token verification is configured", warning(t, logs))
		for _, path := range []string{"/ads", "/ads/import", "/ads/7"} {
			method := "POST"
			if path == "/ads/7" {
				method = "DELETE"
			}
			for _, tc := range []struct {
				value            string
				status           int
				challenge, delay string
			}{
				{batchOwner, 401, `Bearer realm="ads-api"`, ""},
				{"Bearer bad token", 400, `Bearer realm="ads-api", error="invalid_request"`, ""},
				{"Bearer current", 503, "", "1"},
			} {
				r := httptest.NewRequest(method, path, nil)
				r.Header.Set("Authorization", tc.value)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				require.Equal(t, tc.status, w.Code)
				require.Empty(t, w.Body.Bytes())
				require.Equal(t, tc.challenge, w.Header().Get("WWW-Authenticate"))
				require.Equal(t, tc.delay, w.Header().Get("Retry-After"))
				require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))
		require.Equal(t, 200, w.Code)
		require.Empty(t, logs)
	})
	cfg := auth.Config{Endpoint: "https://issuer.invalid/check", Issuer: "https://issuer.invalid", ClientID: "fixture-client", ClientSecret: "fixture-private"}
	t.Setenv("DATABASE_URL", "://invalid")
	t.Setenv("ADS_AUTH_CLIENT_SECRET", cfg.ClientSecret)
	check := func() {
		t.Helper()
		err := run(func(context.Context, string, http.Handler) error { t.Fatal("served with invalid issuer"); return nil })
		require.EqualError(t, err, "configure the ads HTTPS issuer, introspection URL and client credentials together")
	}
	check()
	t.Setenv("ADS_AUTH_INTROSPECTION_URL", cfg.Endpoint)
	t.Setenv("ADS_AUTH_ISSUER", cfg.Issuer)
	t.Setenv("ADS_AUTH_CLIENT_ID", cfg.ClientID)
	require.Equal(t, cfg, Load().Auth)
	t.Setenv("ADS_AUTH_INTROSPECTION_URL", "http://issuer.invalid/private")
	check()
}

func warning(t *testing.T, logs receiptLog) string {
	t.Helper()
	var fields map[string]string
	require.NoError(t, json.Unmarshal([]byte(receive(t, logs)), &fields))
	require.Len(t, fields, 3)
	require.Equal(t, "WARN", fields["level"])
	require.NotEmpty(t, fields["time"])
	return fields["msg"]
}

func TestAuthDiagnostics(t *testing.T) {
	const provider = "ad token verification unavailable or timed out"
	const capacity = "ad token verification at capacity"
	const invalid = "invalid ad token verification response"
	s := newTestIssuer(t, batchOwner)
	logs := make(receiptLog, 128)
	verify := tokenVerifier(s.client(t), slog.New(slog.NewJSONHandler(logs, nil)))
	for _, token := range []string{"current", "inactive", "importer"} {
		_, _, err := verify(t.Context(), token)
		require.NoError(t, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := verify(ctx, "private")
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = verify(t.Context(), "bad.scope")
	require.ErrorIs(t, err, auth.ErrInvalidResponse)
	_, _, err = verify(t.Context(), "unavailable")
	require.ErrorIs(t, err, auth.ErrUnavailable)
	require.ElementsMatch(t, []string{invalid, provider}, []string{warning(t, logs), warning(t, logs)})

	synctest.Test(t, func(t *testing.T) {
		log := make(receiptLog, 64)
		gate := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(gate) })
		defer unblock()
		sink := &blockingWarnings{Handler: slog.NewJSONHandler(log, nil), gate: gate}
		check := withDiagnostics(func(ctx context.Context, token string) (model.UserID, string, error) {
			switch token {
			case "busy":
				return "", "", auth.ErrCapacity
			case "malformed":
				return "", "", auth.ErrInvalidResponse
			case "timeout":
				return "", "", auth.ErrUnavailable
			case "cancel":
				return "", "", context.Canceled
			}
			return batchOwner, "ads:write", nil
		}, slog.New(sink))
		check(t.Context(), "cancel")
		check(t.Context(), "success")
		synctest.Wait()
		require.Zero(t, sink.started.Load())
		burst := func() {
			var done atomic.Int32
			for range 32 {
				go func() {
					for _, token := range []string{"busy", "timeout", "malformed"} {
						_, _, err := check(t.Context(), token)
						assert.Error(t, err)
					}
					done.Add(1)
				}()
			}
			synctest.Wait()
			require.EqualValues(t, 32, done.Load(), "a blocked logger delayed verification")
		}
		burst()
		time.Sleep(2 * time.Minute)
		burst()
		require.EqualValues(t, 3, sink.started.Load())
		unblock()
		synctest.Wait()
		for round := range 2 {
			require.Len(t, log, 3)
			require.ElementsMatch(t, []string{capacity, invalid, provider}, []string{warning(t, log), warning(t, log), warning(t, log)})
			if round == 0 {
				time.Sleep(time.Minute - time.Nanosecond)
				burst()
				require.Empty(t, log)
				time.Sleep(time.Nanosecond)
				burst()
			}
		}
	})
	require.Empty(t, logs)
}

type blockingWarnings struct {
	slog.Handler
	gate    chan struct{}
	started atomic.Int32
}

func (b *blockingWarnings) Handle(ctx context.Context, r slog.Record) error {
	b.started.Add(1)
	<-b.gate
	return b.Handler.Handle(ctx, r)
}
