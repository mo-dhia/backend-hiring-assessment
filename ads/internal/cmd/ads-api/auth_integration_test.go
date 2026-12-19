package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	usersapi "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg/api"
)

type observedDeletes struct {
	dao.DAO
	calls atomic.Int32
}

func (d *observedDeletes) DeleteAdByID(ctx context.Context, id domain.AdID, owner domain.UserID) error {
	d.calls.Add(1)
	return d.DAO.DeleteAdByID(ctx, id, owner)
}

type authFixture struct {
	*importFixture
	issuer *testIssuer
	store  *observedDeletes
	logs   receiptLog
	users  atomic.Int32
}

func setupAuth(t *testing.T) *authFixture {
	t.Helper()
	f := &authFixture{importFixture: setupManual(t), logs: make(receiptLog, 32)}
	f.issuer = newTestIssuer(t, f.owner)
	f.store = &observedDeletes{DAO: f.pool(f.db.Config().Copy())}
	users := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.users.Add(1)
		assert.Empty(t, r.Header.Values("Authorization"))
		assert.Empty(t, r.Header.Values("Cookie"))
		assert.Empty(t, r.URL.RawQuery)
		fmt.Fprintf(w, `{"user_id":%q,"nickname":"seller"}`, batchOwner)
	}))
	t.Cleanup(users.Close)
	logger := slog.New(slog.NewJSONHandler(f.logs, nil))
	verify := tokenVerifier(f.issuer.client(t), logger)
	f.router = newRouter(verify, f.store, usersapi.NewClient(users.URL, time.Second), logger)
	return f
}

func (f *authFixture) snapshotAll() string { return f.state() + f.sequence() }

func (f *authFixture) send(method, path, body, key string, headers []string, calls, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequestWithContext(f.ctx, method, path, strings.NewReader(body))
	for _, value := range headers {
		r.Header.Add("Authorization", value)
	}
	r.Header.Set("X-User-ID", otherOwner)
	r.Header.Set("Cookie", "owner="+otherOwner)
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	before := f.issuer.calls.Load()
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	require.Equal(f.t, status, w.Code, method+" "+path)
	require.EqualValues(f.t, calls, f.issuer.calls.Load()-before)
	if status >= 400 || status == 204 {
		require.Empty(f.t, w.Body.Bytes())
	}
	if status == 503 {
		require.Equal(f.t, []string{"1"}, w.Header().Values("Retry-After"))
	}
	if status == 401 || status == 403 || status == 503 {
		require.Equal(f.t, "no-store", w.Header().Get("Cache-Control"))
	}
	for _, v := range []string{"fixture-private", "issuer-private", "fixture-client", "Bearer current", "Bearer renewed", f.issuer.server.URL} {
		require.NotContains(f.t, fmt.Sprint(w.Header())+w.Body.String(), v)
	}
	return w
}

func (f *authFixture) post(token string, status int) int64 {
	f.t.Helper()
	w := f.send("POST", "/ads?user_id="+otherOwner, manualBody, "", []string{"Bearer " + token}, 1, status)
	return manualResult(f.t, w, status)
}
func (f *authFixture) batch(token, key, body string, status int) []int64 {
	f.t.Helper()
	w := f.send("POST", "/ads/import", body, key, []string{"Bearer " + token}, 1, status)
	return resultIDs(f.t, w, status)
}
func (f *authFixture) remove(token string, id int64, status int) {
	f.t.Helper()
	f.send("DELETE", fmt.Sprintf("/ads/%d", id), "", "", []string{"Bearer " + token}, 1, status)
}

func TestAuthenticatedWritesPostgres(t *testing.T) {
	t.Run("identity", testWriteIdentity)
	t.Run("isolation", testGrantIsolation)
	t.Run("renewed_token", func(t *testing.T) {
		f := setupAuth(t)
		tx := f.hold(ownerLock, f.owner)
		first := f.asyncRequest(f.ctx, "POST", "/ads", "current", manualBody)
		f.blocked(1)
		// A new token for the same seller must use the same manual slot.
		duplicate := receive(t, f.asyncRequest(f.ctx, "POST", "/ads", "renewed", manualBody))
		require.Equal(t, 503, duplicate.Code)
		require.Equal(t, "1", duplicate.Header().Get("Retry-After"))
		require.Empty(t, duplicate.Header().Values("Cache-Control"))
		f.checkPublished(f.post("other", 201), otherOwner)
		f.blocked(1)
		require.NoError(t, tx.Rollback(f.ctx))
		f.checkPublished(manualResult(t, receive(t, first), 201), f.owner)
		require.Len(t, f.events(), 2)
	})
	t.Run("outage", testVerifierOutage)
	t.Run("revocation", testRevocation)
	t.Run("cancel_delete", testCancelDelete)
	t.Run("delete_body", testVerifiedDeleteBody)
}

func testWriteIdentity(t *testing.T) {
	f := setupAuth(t)
	// Both bodies would create ads on HTTP/1.1. Reject them before
	// verification, receipt reservation or sequence allocation.
	s := httptest.NewServer(f.router)
	defer s.Close()
	initial := f.snapshotAll()
	for _, tc := range []struct{ path, body string }{{"/ads", manualBody}, {"/ads/import", batchJSON}} {
		headers := fmt.Sprintf("Authorization: Bearer current\r\nContent-Length: %d\r\n", len(tc.body))
		if tc.path == "/ads/import" {
			headers += "Idempotency-Key: catalog\r\n"
		}
		rejectLegacyWrite(t, s.Listener.Addr().String(), "POST", tc.path, headers, tc.body)
		require.Zero(t, f.issuer.calls.Load(), tc.path)
		require.Equal(t, initial, f.snapshotAll(), tc.path)
	}

	first := f.post("current", 201)
	f.checkPublished(first, f.owner)
	afterPost := f.snapshotAll()
	w := f.send("GET", "/ads?user_id="+f.owner+"&access_token=fixture-private", "", "", nil, 0, 200)
	var list struct{ Ads []struct{ ID int64 } }
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Ads, 1)
	require.Equal(t, first, list.Ads[0].ID)
	f.send("GET", "/ads?title=bike;access_token=fixture-private", "", "", nil, 0, 400)
	require.Zero(t, f.users.Load())
	require.Equal(t, afterPost, f.snapshotAll())
	for range 4 {
		f.checkPublished(f.post("renewed", 201), f.owner)
	}
	require.Len(t, f.events(), 5)
	before := f.snapshotAll()
	f.post("manual", 429)
	f.remove("other", first, 404)
	require.Equal(t, before, f.snapshotAll())

	history := f.history()
	batch := f.batch("current", "catalog", batchJSON, 201)
	snapshot := f.snapshotAll()
	require.Equal(t, batch, f.batch("renewed", "catalog", batchJSON, 201))
	f.batch("importer", "catalog", "{}", 409)
	require.Equal(t, snapshot, f.snapshotAll())
	other := f.batch("other", "catalog", batchJSON, 201)
	unkeyed := f.batch("importer", "", batchJSON, 201)
	require.Len(t, f.rows(), 11)
	for _, b := range []struct {
		ids   []int64
		owner string
	}{{batch, f.owner}, {other, otherOwner}, {unkeyed, f.owner}} {
		require.Len(t, b.ids, 2)
		for i, id := range b.ids {
			var valid bool
			require.NoError(t, f.db.QueryRow(f.ctx, `SELECT user_id=$2::uuid AND title=$3 AND created_at IS NOT NULL FROM ads WHERE id=$1`, id, b.owner, []string{"bike", "desk"}[i]).Scan(&valid))
			require.True(t, valid)
		}
	}
	f.countReceipts(2)
	require.Equal(t, history, f.history())
	f.remove("renewed", first, 204)
	f.remove("current", first, 404)
	f.send("GET", fmt.Sprintf("/ads/%d", first), "", "", nil, 0, 404)
	require.Equal(t, history, f.history())
	f.post("current", 429)
	// A canonical subject can also address pre-cutover rows.
	f.remove("current", 2, 404)
	f.remove("other", 2, 204)
	f.send("GET", "/ads/2", "", "", nil, 0, 404)
	require.Empty(t, f.logs)
}

func testGrantIsolation(t *testing.T) {
	f := setupAuth(t)
	id := f.post("manual", 201)
	f.batch("importer", "existing", batchJSON, 201)
	before := f.snapshotAll()
	f.batch("manual", "existing", batchJSON, 403)
	f.batch("manual", "", "{}", 403)
	f.batch("manual", "fresh", batchJSON, 403)
	f.post("importer", 403)
	blank := `{"title":"","price_cents":0,"photo_url":""}`
	f.send("POST", "/ads", blank, "", []string{"Bearer importer"}, 1, 403)
	rejected := f.send("POST", "/ads", blank, "", []string{"Bearer manual"}, 1, 400)
	require.Empty(t, rejected.Header().Values("WWW-Authenticate"))
	require.Empty(t, rejected.Header().Values("Cache-Control"))
	f.remove("importer", id, 403)
	for _, tc := range []struct {
		headers       []string
		calls, status int
	}{
		{[]string{f.owner}, 0, 401}, {[]string{"Bearer current", "Bearer current"}, 0, 400},
		{[]string{"Bearer inactive"}, 1, 401}, {[]string{"Bearer bad.subject"}, 1, 401},
		{[]string{"Bearer missing"}, 1, 401}, {[]string{"Bearer bad.type"}, 1, 503},
		{[]string{"Bearer bad.scope"}, 1, 503},
	} {
		f.send("POST", "/ads", manualBody, "", tc.headers, tc.calls, tc.status)
		require.Equal(t, before, f.snapshotAll())
	}
	require.Equal(t, "invalid ad token verification response", warning(t, f.logs))
	require.Zero(t, f.store.calls.Load())
}

func testRevocation(t *testing.T) {
	f := setupAuth(t)
	id := f.post("current", 201)
	f.issuer.revoked.Store(true)
	before := f.snapshotAll()
	f.remove("current", id, 401)
	f.batch("current", "fresh", batchJSON, 401)
	require.Equal(t, before, f.snapshotAll())
	require.Zero(t, f.store.calls.Load())
	require.Empty(t, f.logs)
}

func (f *authFixture) asyncRequest(ctx context.Context, method, path, token, body string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	go func() {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		done <- w
	}()
	return done
}

func testVerifierOutage(t *testing.T) {
	f := setupAuth(t)
	before := f.snapshotAll()
	blocked := f.issuer.hold(t)
	ctx, cancel := context.WithCancel(f.ctx)
	canceled := f.asyncRequest(ctx, "POST", "/ads", "current", manualBody)
	require.Equal(t, "current", receive(t, blocked.entered))
	cancel()
	manualResult(t, receive(t, canceled), 503)
	receive(t, blocked.canceled)
	blocked.resume()
	require.Empty(t, f.logs)
	require.Equal(t, before, f.snapshotAll())

	// Hold all 16 issuer calls before taking any upload or storage slots.
	blocked = f.issuer.hold(t)
	var pending []<-chan *httptest.ResponseRecorder
	for range 16 {
		pending = append(pending, f.asyncRequest(f.ctx, "POST", "/ads/import", "importer", "{}"))
	}
	for range pending {
		require.Equal(t, "importer", receive(t, blocked.entered))
	}
	require.EqualValues(t, 17, f.issuer.calls.Load())
	f.send("POST", "/ads", manualBody, "", []string{"Bearer manual"}, 0, 503)
	f.send("GET", "/ads", "", "", []string{"Bearer current"}, 0, 200)
	f.send("HEAD", "/health", "", "", nil, 0, 200)
	f.send("GET", "/ads/1?access_token=private", "", "", []string{"Bearer current"}, 0, 200)
	require.EqualValues(t, 1, f.users.Load())
	require.Equal(t, before, f.snapshotAll())
	blocked.resume()
	for _, done := range pending {
		require.Empty(t, resultIDs(t, receive(t, done), 201))
	}
	require.Equal(t, "ad token verification at capacity", warning(t, f.logs))
	require.Equal(t, before, f.snapshotAll())
	f.issuer.pause.Store(nil)
	f.post("unavailable", 503)
	require.Equal(t, before, f.snapshotAll())
	f.checkPublished(f.post("current", 201), f.owner)
	f.issuer.server.Close()
	before = f.snapshotAll()
	f.send("POST", "/ads/import", batchJSON, "key", []string{"Bearer current"}, 0, 503)
	require.Equal(t, before, f.snapshotAll())
	require.Equal(t, "ad token verification unavailable or timed out", warning(t, f.logs))
	require.Empty(t, f.logs)
}

func testCancelDelete(t *testing.T) {
	f := setupAuth(t)
	id := f.post("current", 201)
	before := f.snapshotAll()
	tx := f.hold("SELECT id FROM ads WHERE id=$1 FOR UPDATE", id)
	observer, stop := context.WithTimeout(f.ctx, 1500*time.Millisecond)
	defer stop()
	parent, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := f.asyncRequest(parent, "DELETE", fmt.Sprintf("/ads/%d", id), "current", "")
	var pid int
	require.Eventually(t, func() bool {
		return tx.QueryRow(observer, `SELECT pid FROM pg_locks WHERE relation='ads'::regclass AND mode='RowExclusiveLock'
        AND pg_backend_pid()=ANY(pg_blocking_pids(pid))`).Scan(&pid) == nil
	}, time.Second, 5*time.Millisecond, "DELETE never waited for the row")
	require.EqualValues(t, 2, f.issuer.calls.Load())
	cancel()
	select {
	case w := <-done:
		require.Equal(t, 500, w.Code)
		require.Empty(t, w.Header().Values("Retry-After"))
		require.Empty(t, w.Body.Bytes())
	case <-observer.Done():
		t.Fatal("caller cancellation did not stop DELETE")
	}
	require.Eventually(t, func() bool {
		var gone bool
		return tx.QueryRow(observer, `SELECT NOT EXISTS(SELECT FROM pg_locks WHERE pid=$1 AND relation='ads'::regclass)`, pid).Scan(&gone) == nil && gone
	}, time.Second, 5*time.Millisecond, "DELETE still holds the relation lock")
	require.NoError(t, observer.Err())
	require.NoError(t, tx.Rollback(f.ctx))
	require.Equal(t, before, f.snapshotAll())
	require.EqualValues(t, 1, f.store.calls.Load())
}

type observeRead struct {
	io.ReadCloser
	started chan struct{}
}

func (b observeRead) Read(p []byte) (int, error) { close(b.started); return b.ReadCloser.Read(p) }

func testVerifiedDeleteBody(t *testing.T) {
	f := setupAuth(t)
	id := f.post("current", 201)
	before := f.snapshotAll()
	path := fmt.Sprintf("/ads/%d", id)
	finished := make(chan error, 4)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.router.ServeHTTP(w, r)
		finished <- r.Context().Err()
	})
	s := httptest.NewServer(handler)
	defer s.Close()
	for _, incomplete := range []bool{true, false} {
		b := f.issuer.hold(t)
		conn, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
		require.NoError(t, err)
		defer conn.Close()
		length := ""
		if incomplete {
			length = "Content-Length: 1\r\n"
		}
		_, err = fmt.Fprintf(conn, "DELETE %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer current\r\n%s\r\n", path, length)
		require.NoError(t, err)
		require.Equal(t, "current", receive(t, b.entered))
		require.NoError(t, conn.Close())
		if !incomplete {
			receive(t, b.canceled)
		}
		b.resume()
		err = receive(t, finished)
		if !incomplete {
			require.ErrorIs(t, err, context.Canceled)
		}
		require.Zero(t, f.store.calls.Load())
		require.Equal(t, before, f.snapshotAll())
	}
	f.issuer.pause.Store(nil)
	c, err := net.DialTimeout("tcp", s.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(c, "DELETE %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer current\r\nContent-Length: 1\r\nExpect: 100-continue\r\n\r\n", path)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	require.NoError(t, err)
	require.Equal(t, 400, resp.StatusCode)
	require.True(t, resp.Close)
	resp.Body.Close()
	receive(t, finished)
	require.Zero(t, f.store.calls.Load())
	require.Equal(t, before, f.snapshotAll())

	started := make(chan struct{})
	h2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor)
		if r.ContentLength < 0 {
			// Supply the open stream's zero declaration at the handler boundary.
			r.ContentLength = 0
			r.Header.Set("Content-Length", "0")
			r.Body = observeRead{r.Body, started}
		}
		handler.ServeHTTP(w, r)
	}))
	h2.EnableHTTP2 = true
	h2.StartTLS()
	defer h2.Close()
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, "DELETE", h2.URL+path, reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer current")
	done := make(chan error, 1)
	go func() {
		resp, err := h2.Client().Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	receive(t, started)
	require.EqualValues(t, 5, f.issuer.calls.Load())
	// Keep the writer open until the server observes a reset. Closing it
	// here can race the reset with a legitimate empty END_STREAM.
	cancel()
	require.ErrorIs(t, receive(t, done), context.Canceled)
	require.ErrorIs(t, receive(t, finished), context.Canceled)
	writer.Close()
	require.Zero(t, f.store.calls.Load())
	require.Equal(t, before, f.snapshotAll())
	req, err = http.NewRequestWithContext(f.ctx, "DELETE", h2.URL+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer current")
	resp, err = h2.Client().Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	receive(t, finished)
	require.Equal(t, 204, resp.StatusCode)
	require.EqualValues(t, 1, f.store.calls.Load())
	require.Empty(t, f.rows())
	require.Len(t, f.events(), 1)
}
