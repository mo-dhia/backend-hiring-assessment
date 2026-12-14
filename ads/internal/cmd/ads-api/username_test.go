package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	mockdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/mock"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	usersclient "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg"
	usersapi "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg/api"
	mockusers "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg/mock"
)

func detailRequest(ctx context.Context, router http.Handler, id int) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/ads/%d?user_id=other", id), nil)
	req.Header.Set("Authorization", "other")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for test signal")
		var zero T
		return zero
	}
}

func TestAdUsername(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var calls atomic.Int32
	var response atomic.Value
	started, stopped := make(chan struct{}, 2), make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/v1/users/seller", r.RequestURI)
		assert.Empty(t, r.Header.Get("Authorization"))
		calls.Add(1)
		switch response.Load() {
		case "missing":
			w.WriteHeader(http.StatusNotFound)
		case "outage":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "malformed":
			fmt.Fprint(w, `{"user_id":`)
		case "mismatched":
			fmt.Fprint(w, `{"user_id":"other","nickname":"wrong"}`)
		case "stalled body":
			w.(http.Flusher).Flush()
			started <- struct{}{}
			select {
			case <-r.Context().Done():
				stopped <- struct{}{}
			case <-ctx.Done():
				t.Error("identity request outlived the test")
			}
		case "success":
			fmt.Fprint(w, `{"user_id":"seller","nickname":"Sam"}`)
		default:
			t.Error("unexpected identity call")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	store := mockdao.New(t)
	ad := domain.Ad{ID: 7, UserID: "seller"}
	store.On("GetAdByID", mock.Anything, ad.ID).Return(ad, nil)
	store.On("SearchAds", mock.Anything, adsdao.SearchAdsRequest{}).Return([]domain.Ad{ad}, nil).Once()
	router := Config{IdentityURL: srv.URL, IdentityTimeout: 500 * time.Millisecond}.router(store)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, "GET", "/ads", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Zero(t, calls.Load())
	for _, failure := range []string{"missing", "outage", "malformed", "mismatched"} {
		t.Run(failure, func(t *testing.T) {
			before := calls.Load()
			response.Store(failure)
			assertUsername(t, detailRequest(ctx, router, 7), "null")
			require.Equal(t, before+1, calls.Load())
		})
	}
	before := calls.Load()
	response.Store("stalled body")
	assertUsername(t, detailRequest(ctx, router, 7), "null")
	receive(t, started)
	receive(t, stopped)

	caller, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan *httptest.ResponseRecorder, 1)
	workers.Go(func() { done <- detailRequest(caller, router, 7) })
	receive(t, started)
	stop()
	assert.Equal(t, http.StatusInternalServerError, receive(t, done).Code)
	receive(t, stopped)
	response.Store("success")
	assertUsername(t, detailRequest(ctx, router, 7), `"Sam"`)
	assertUsername(t, detailRequest(ctx, Config{IdentityURL: ":bad-url"}.router(store), 7), "null")
	require.Equal(t, before+3, calls.Load())
}

func TestHeadAd(t *testing.T) {
	store := mockdao.New(t)
	users := mockusers.New(t)
	ad := domain.Ad{ID: 7, UserID: "seller"}
	store.On("GetAdByID", mock.Anything, ad.ID).Return(ad, nil).Twice()
	store.On("GetAdByID", mock.Anything, domain.AdID(8)).Return(domain.Ad{}, adsdao.ErrNotFound).Once()
	store.On("GetAdByID", mock.Anything, domain.AdID(9)).Return(domain.Ad{}, errors.New("offline")).Once()
	users.On("GetUserByID", mock.Anything, ad.UserID).Return(usersclient.User{UserID: ad.UserID, Nickname: "Sam"}, nil).Once()
	users.On("GetUserByID", mock.Anything, ad.UserID).Return(usersclient.User{}, context.DeadlineExceeded).Once()

	srv := httptest.NewServer(newRouter(store, users, slog.New(slog.DiscardHandler)))
	defer srv.Close()
	check := func(method, path string, status, totalLookups int) {
		t.Helper()
		// A HEAD-aware client hides any bytes the server sends after the headers.
		conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		req := httptest.NewRequest(method, path, nil)
		req.Close = true
		require.NoError(t, req.Write(conn))
		wire, err := io.ReadAll(conn)
		require.NoError(t, err)
		_, body, ok := bytes.Cut(wire, []byte("\r\n\r\n"))
		require.True(t, ok)
		require.Empty(t, body)

		resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, status, resp.StatusCode)
		if method == http.MethodHead && status == http.StatusOK {
			require.Equal(t, []string{"application/json"}, resp.Header.Values("Content-Type"))
		}
		users.AssertNumberOfCalls(t, "GetUserByID", totalLookups)
	}

	check("GET", "/health", 200, 0)
	check("HEAD", "/ads/bad", 400, 0)
	check("HEAD", "/ads/-9223372036854775809", 400, 0)
	check("HEAD", "/ads/9223372036854775808", 400, 0)
	check("HEAD", "/ads/8", 404, 0)
	check("HEAD", "/ads/9", 500, 0)
	check("HEAD", "/ads/7", 200, 1)
	check("HEAD", "/ads/7", 200, 2) // The seller lookup timed out.
}

// A controllable lookup keeps saturation independent of the HTTP timeout.
type gatedUsers struct {
	usersclient.UserClient
	started chan domain.UserID
	release <-chan struct{}
}

func (u *gatedUsers) GetUserByID(ctx context.Context, id domain.UserID) (usersclient.User, error) {
	u.started <- id
	switch id {
	case "error":
		return usersclient.User{}, errors.New("identity down")
	case "timeout":
		return u.UserClient.GetUserByID(ctx, id)
	case "overflow":
		return usersclient.User{UserID: id, Nickname: "unexpected"}, nil
	}
	select {
	case <-ctx.Done():
		return usersclient.User{}, ctx.Err()
	case <-u.release:
		return usersclient.User{UserID: id, Nickname: id.String()}, nil
	}
}

type stalledLog struct {
	slog.Handler
	release <-chan struct{}
	writes  atomic.Int32
}

func (l *stalledLog) Handle(ctx context.Context, record slog.Record) error {
	l.writes.Add(1)
	<-l.release
	return l.Handler.Handle(ctx, record)
}

func TestUsernameConcurrency(t *testing.T) {
	// The real timeout scenario below uses a safety deadline. Check the
	// no-queue guarantee separately without depending on machine speed.
	t.Run("overflow returns immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var requests sync.WaitGroup
			defer requests.Wait() // Release both gates before joining requests on a failed assertion.
			var warnings bytes.Buffer
			gate, unblock := context.WithCancel(t.Context())
			sink := &stalledLog{Handler: slog.NewJSONHandler(&warnings, nil), release: gate.Done()}
			defer unblock()

			const limit = usecase.MaxIdentityLookups
			release := make(chan struct{})
			defer close(release)
			users := &gatedUsers{started: make(chan domain.UserID, limit+1), release: release}
			store := mockdao.New(t)
			for id, name := range []domain.UserID{"held", "overflow"} {
				ad := domain.Ad{ID: domain.AdID(id), UserID: name}
				store.On("GetAdByID", mock.Anything, ad.ID).Return(ad, nil)
			}
			router := newRouter(store, users, slog.New(sink))
			for range limit {
				requests.Go(func() { detailRequest(t.Context(), router, 0) })
			}
			synctest.Wait()
			require.Len(t, users.started, limit)
			overflow := func() {
				t.Helper()
				start := time.Now()
				done := make(chan *httptest.ResponseRecorder, 1)
				requests.Go(func() { done <- detailRequest(t.Context(), router, 1) })
				synctest.Wait()
				select {
				case rec := <-done:
					assertUsername(t, rec, "null")
				default:
					t.Fatal("overflow waited for the blocked log sink or queued a request")
				}
				assert.Zero(t, time.Since(start))
				require.Len(t, users.started, limit)
				require.EqualValues(t, 1, sink.writes.Load())
			}
			overflow()
			time.Sleep(2 * time.Minute) // Even past the normal interval, a blocked write must stay alone.
			overflow()
			unblock()
			synctest.Wait()
			overflow() // Suppress new warnings for a minute after the write completes.
			var entry map[string]any
			require.NoError(t, json.Unmarshal(warnings.Bytes(), &entry))
			delete(entry, "time")
			assert.Equal(t, map[string]any{"level": "WARN", "msg": "seller username unavailable", "reason": "capacity"}, entry)
		})
	})

	const limit = usecase.MaxIdentityLookups
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	stall := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stall <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer srv.Close()
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	gate, release := context.WithCancel(ctx)
	defer release()
	users := &gatedUsers{
		UserClient: usersapi.NewClient(srv.URL, 500*time.Millisecond),
		started:    make(chan domain.UserID, limit+8),
		release:    gate.Done(),
	}
	store := mockdao.New(t)
	for id, name := range []domain.UserID{"held", "cancel", "overflow", "error", "timeout", "replacement"} {
		ad := domain.Ad{ID: domain.AdID(id), UserID: name}
		store.On("GetAdByID", mock.Anything, ad.ID).Return(ad, nil)
	}
	router := newRouter(store, users, slog.New(slog.DiscardHandler))
	start := func(ctx context.Context, id int) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		workers.Go(func() { done <- detailRequest(ctx, router, id) })
		return done
	}
	held := make([]<-chan *httptest.ResponseRecorder, limit-1)
	for i := range held {
		held[i] = start(ctx, 0)
	}
	for range held {
		require.Equal(t, domain.UserID("held"), receive(t, users.started))
	}
	caller, stop := context.WithCancel(ctx)
	defer stop()
	active := start(caller, 1)
	require.Equal(t, domain.UserID("cancel"), receive(t, users.started))
	overflow := func() {
		t.Helper()
		assertUsername(t, receive(t, start(ctx, 2)), "null")
		require.Empty(t, users.started)
	}
	overflow()
	alreadyDone, stopEarly := context.WithCancel(ctx)
	stopEarly()
	require.Equal(t, http.StatusInternalServerError, receive(t, start(alreadyDone, 2)).Code)
	require.Empty(t, users.started)
	stop()
	require.Equal(t, http.StatusInternalServerError, receive(t, active).Code)

	// Exactly one slot must remain usable after each failure while the
	// original 63 are still occupied. An unexpected fallback alone is ambiguous.
	for id, name := range []domain.UserID{"error", "timeout"} {
		done := start(ctx, id+3)
		require.Equal(t, name, receive(t, users.started))
		assertUsername(t, receive(t, done), "null")
	}
	receive(t, stall)
	replacement := start(ctx, 5)
	require.Equal(t, domain.UserID("replacement"), receive(t, users.started))
	overflow()
	release()
	assertUsername(t, receive(t, replacement), `"replacement"`)
	for _, done := range held {
		assertUsername(t, receive(t, done), `"held"`)
	}
	// A success-only leak would leave all slots occupied now.
	assertUsername(t, receive(t, start(ctx, 5)), `"replacement"`)
}

func TestBlockedIdentityDials(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"user_id":"seller","nickname":"Sam"}`)
	}))
	defer srv.Close()
	old := http.DefaultTransport
	tr := old.(*http.Transport).Clone()
	http.DefaultTransport = tr
	defer func() { http.DefaultTransport = old }()
	defer tr.CloseIdleConnections()
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()

	// The transport may continue dialing after the requesting caller leaves.
	// Hold those dials open across multiple client timeouts.
	const limit = usecase.MaxIdentityLookups
	gate, release := context.WithCancel(ctx)
	started := make(chan struct{}, limit+4)
	finished := make(chan struct{}, limit+4)
	var attempts atomic.Int32
	dial := tr.DialContext
	tr.DialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		attempts.Add(1)
		started <- struct{}{}
		defer func() { finished <- struct{}{} }()
		select {
		case <-gate.Done():
			return dial(dialCtx, network, addr)
		case <-dialCtx.Done():
			return nil, dialCtx.Err()
		}
	}
	// On an early test failure release the dials before waiting for workers.
	defer release()
	client := usersapi.NewClient(srv.URL, 0)
	for range limit {
		caller, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		workers.Go(func() {
			_, err := client.GetUserByID(caller, "seller")
			done <- err
		})
		receive(t, started)
		stop()
		require.ErrorIs(t, receive(t, done), context.Canceled)
	}
	store := mockdao.New(t)
	store.On("GetAdByID", mock.Anything, domain.AdID(7)).Return(domain.Ad{ID: 7, UserID: "seller"}, nil)
	router := Config{IdentityURL: srv.URL, IdentityTimeout: 100 * time.Millisecond}.router(store)
	for range 2 {
		assertUsername(t, detailRequest(ctx, router, 7), "null")
	}

	acquiring := make(chan struct{}, 1)
	trace := &httptrace.ClientTrace{GetConn: func(string) { acquiring <- struct{}{} }}
	caller, stop := context.WithCancel(httptrace.WithClientTrace(ctx, trace))
	defer stop()
	done := make(chan *httptest.ResponseRecorder, 1)
	slow := Config{IdentityURL: srv.URL, IdentityTimeout: 2 * time.Second}.router(store)
	workers.Go(func() { done <- detailRequest(caller, slow, 7) })
	receive(t, acquiring)
	stop()
	require.Equal(t, http.StatusInternalServerError, receive(t, done).Code)
	require.EqualValues(t, limit, attempts.Load())
	require.Empty(t, finished)
	release()
	for range limit {
		receive(t, finished)
	}
	assertUsername(t, detailRequest(ctx, slow, 7), `"Sam"`)
}
