package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	adsdao "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/postgres"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	adshttp "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/http"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
	mockusers "github.mpi-internal.com/leboncoin/backend-hiring-assessment/users/pkg/mock"
)

func TestDeleteAdByIDPostgres(t *testing.T) {
	cfg := deleteTestConfig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, _ := newDeleteTestStore(t, ctx, cfg)
	var calls, verifications atomic.Int32
	verify := func(ctx context.Context, token string) (model.UserID, string, error) {
		verifications.Add(1)
		return fixtureIdentity(ctx, token)
	}
	deleteAd := usecase.NewDeleteAdByIDFunc(store)
	router := adshttp.NewRouter(verify, adshttp.Usecases{
		DeleteAd: func(ctx context.Context, id domain.AdID, user domain.UserID) error {
			calls.Add(1)
			return deleteAd(ctx, id, user)
		},
		GetAd: usecase.NewGetAdByIDFunc(store, mockusers.New(t), slog.Default()),
	})
	const owner = "aaaaaaaa-0000-0000-0000-000000000001"
	const other = "bbbbbbbb-0000-0000-0000-000000000002"
	const targetID domain.AdID = 4294967297
	target := "/ads/" + targetID.String()

	request := func(method, path, caller string) int {
		req := httptest.NewRequestWithContext(ctx, method, path, nil)
		if caller != "" {
			req.Header.Set("Authorization", fixtureHeader(caller))
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}

	// Compare complete persisted rows, regardless of the order returned by SearchAds.
	snapshot := func() map[domain.AdID]domain.Ad {
		t.Helper()
		ads, err := store.SearchAds(ctx, adsdao.SearchAdsRequest{})
		require.NoError(t, err)
		byID := make(map[domain.AdID]domain.Ad, len(ads))
		for _, ad := range ads {
			byID[ad.ID] = ad
		}
		return byID
	}
	want := snapshot()
	require.Len(t, want, 3)
	require.Contains(t, want, targetID)

	t.Run("http10", func(t *testing.T) {
		s := httptest.NewServer(router)
		defer s.Close()
		auth := "Authorization: " + fixtureHeader(owner) + "\r\n"
		for _, headers := range []string{
			auth + "Transfer-Encoding: chunked\r\n",
			auth + "Transfer-Encoding: chunked\r\nContent-Length: 0\r\n",
			auth, "", auth + "Content-Length: 42\r\n",
		} {
			partial := ""
			if strings.Contains(headers, "Length: 42") {
				partial = "{"
			}
			rejectLegacyWrite(t, s.Listener.Addr().String(), "DELETE", target, headers, partial)
			require.Zero(t, verifications.Load())
			require.Zero(t, calls.Load())
			require.Equal(t, want, snapshot())
		}
		for _, path := range []string{"/" + target, "/other", "/health"} {
			rejectLegacyWrite(t, s.Listener.Addr().String(), "DELETE", path, auth, "")
			require.Zero(t, verifications.Load())
			require.Zero(t, calls.Load())
			require.Equal(t, want, snapshot())
		}
	})
	req := httptest.NewRequestWithContext(ctx, "DELETE", target, strings.NewReader("{}"))
	req.Header.Set("Authorization", fixtureHeader(owner))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Empty(t, rec.Body.Bytes())
	require.Zero(t, calls.Load())
	require.Equal(t, want, snapshot())

	require.Equal(t, http.StatusUnauthorized, request(http.MethodDelete, target, ""))
	require.Equal(t, http.StatusNotFound, request(http.MethodDelete, target+"?user_id="+owner, other))
	require.Equal(t, http.StatusNotFound, request(http.MethodDelete, target, "\xff"))
	require.Equal(t, want, snapshot(), "rejected requests must leave every ad unchanged")

	require.Equal(t, http.StatusNoContent, request(http.MethodDelete, target, owner))
	assert.Equal(t, http.StatusNotFound, request(http.MethodGet, target, ""))
	assert.Equal(t, http.StatusNotFound, request(http.MethodDelete, target, owner))
	delete(want, targetID)
	require.Equal(t, want, snapshot(), "only the requested ad should disappear")

	// PostgreSQL accepts compact UUIDs on creation. The same caller can delete the ad.
	assert.Equal(t, http.StatusNoContent, request(http.MethodDelete, "/ads/2", "bbbbbbbb000000000000000000000002"))
	delete(want, 2)
	assert.Equal(t, want, snapshot())
}

// Observe both the explicit close and socket EOF while the peer is
// still connected, even when it has only sent part of the declared body.
func rejectLegacyWrite(t *testing.T, addr, method, target, headers, payload string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(c, "%s %s HTTP/1.0\r\nHost: localhost\r\nConnection: keep-alive\r\n%s\r\n%s", method, target, headers, payload)
	require.NoError(t, err)
	raw, err := io.ReadAll(c)
	require.NoError(t, err, "waiting for %s %s response and closure", method, target)
	require.Contains(t, string(raw), "\r\nConnection: close\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	for _, name := range []string{"WWW-Authenticate", "Location", "Retry-After", "Cache-Control"} {
		require.Empty(t, resp.Header.Values(name))
	}
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Empty(t, body)
}

func TestConcurrentDeleteAdByIDPostgres(t *testing.T) {
	cfg := deleteTestConfig(t)
	const owner = "aaaaaaaa-0000-0000-0000-000000000001"
	const other = "bbbbbbbb-0000-0000-0000-000000000002"
	for _, tc := range []struct {
		name     string
		newOwner string
		want     []int
	}{
		{"one delete wins", owner, []int{http.StatusNoContent, http.StatusNotFound}},
		{"former owner cannot delete after transfer", other, []int{http.StatusNotFound, http.StatusNotFound}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			store, control := newDeleteTestStore(t, ctx, cfg)
			router := adshttp.NewRouter(fixtureIdentity, adshttp.Usecases{DeleteAd: usecase.NewDeleteAdByIDFunc(store)})

			// The previous owner is visible to readers until this writer commits.
			tx, err := control.Begin(ctx)
			require.NoError(t, err)
			var requests sync.WaitGroup
			// On failure the deferred cancel runs first. Release the row lock and
			// join both requests before the fixture closes the pool.
			t.Cleanup(func() {
				rollback, stop := context.WithTimeout(context.Background(), 5*time.Second)
				defer stop()
				_ = tx.Rollback(rollback)
				requests.Wait()
			})
			tag, err := tx.Exec(ctx, "UPDATE ads SET user_id = $1 WHERE id = 1", tc.newOwner)
			require.NoError(t, err)
			require.Equal(t, int64(1), tag.RowsAffected())

			results := make(chan int, 2)
			for range 2 {
				requests.Go(func() {
					req := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/ads/1", nil)
					req.Header.Set("Authorization", fixtureHeader(strings.ToUpper(owner)))
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					results <- rec.Code
				})
			}

			waitForBlockedDeletes(t, ctx, tx, results)
			require.NoError(t, tx.Commit(ctx))
			var got []int
			for range 2 {
				select {
				case status := <-results:
					got = append(got, status)
				case <-ctx.Done():
					t.Fatalf("DELETE requests did not finish after commit, received %v", got)
				}
			}
			assert.ElementsMatch(t, tc.want, got)

			ad, err := store.GetAdByID(ctx, 1)
			if tc.newOwner == owner {
				require.ErrorIs(t, err, adsdao.ErrNotFound)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.newOwner, ad.UserID.String())
		})
	}
}

// Count distinct blocked sessions on this test's table. The second DELETE
// can be queued behind the first one instead of waiting directly on our lock.
func waitForBlockedDeletes(t *testing.T, ctx context.Context, tx pgx.Tx, results <-chan int) {
	t.Helper()
	const query = `
		SELECT count(DISTINCT pid) FROM pg_locks
		WHERE database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND relation = 'ads'::regclass AND locktype = 'relation'
		  AND pid <> pg_backend_pid() AND cardinality(pg_blocking_pids(pid)) > 0`
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var waiting int
	for waiting < 2 {
		select {
		case status := <-results:
			t.Fatalf("DELETE returned %d before the writer committed", status)
		case <-ctx.Done():
			t.Fatalf("only %d of 2 DELETE requests blocked before the deadline", waiting)
		case <-tick.C:
			require.NoError(t, tx.QueryRow(ctx, query).Scan(&waiting), "last observed %d of 2 blocked requests", waiting)
		}
	}
}

// The control session sees only committed data, even while the DAO holds a transaction.
func committedAds(t *testing.T, ctx context.Context, control *pgx.Conn) string {
	t.Helper()
	var rows string
	require.NoError(t, control.QueryRow(ctx, "SELECT jsonb_agg(a ORDER BY id)::text FROM ads a").Scan(&rows))
	return rows
}

func TestDeleteAdRollbackPostgres(t *testing.T) {
	cfg := deleteTestConfig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, control := newDeleteTestStore(t, ctx, cfg)
	before := committedAds(t, ctx, control)
	tx, err := store.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	// A malformed caller must not abort the surrounding transaction.
	require.ErrorIs(t, tx.DeleteAdByID(ctx, 2, "bad\x00id"), adsdao.ErrNotFound)
	require.NoError(t, tx.DeleteAdByID(ctx, 2, "{bbbb-bbbb-0000-0000-0000-0000-0000-0002}"))
	_, err = tx.GetAdByID(ctx, 2)
	require.ErrorIs(t, err, adsdao.ErrNotFound)

	assert.Equal(t, before, committedAds(t, ctx, control), "uncommitted changes leaked")

	require.NoError(t, tx.Rollback())
	assert.Equal(t, before, committedAds(t, ctx, control), "rollback changed the stored ads")
}

// A context precheck alone cannot stop SQL already waiting on a lock.
func TestCanceledAdQueryPostgres(t *testing.T) {
	cfg := deleteTestConfig(t)
	cfg.RuntimeParams["lock_timeout"] = "15s" // Backstop beyond the test deadline.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			store, control := newDeleteTestStore(t, ctx, cfg)
			before := committedAds(t, ctx, control)
			tx, err := control.Begin(ctx)
			require.NoError(t, err)
			var worker sync.WaitGroup
			t.Cleanup(func() {
				rollback, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = tx.Rollback(rollback)
				worker.Wait()
			})

			// ACCESS EXCLUSIVE blocks ordinary reads as well as deletes.
			_, err = tx.Exec(ctx, "LOCK TABLE ads IN ACCESS EXCLUSIVE MODE")
			require.NoError(t, err)
			query, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			worker.Go(func() {
				if method == http.MethodGet {
					_, err := store.GetAdByID(query, 1)
					done <- err
					return
				}
				done <- store.DeleteAdByID(query, 1, "aaaaaaaa-0000-0000-0000-000000000001")
			})

			// Only our worker can wait on this private table. Keep the lock
			// until pgx's asynchronous cancellation reaches the server.
			waitForAdQuery(t, ctx, tx, true)
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-ctx.Done():
				t.Fatal("query did not return after cancellation")
			}
			waitForAdQuery(t, ctx, tx, false)
			require.NoError(t, tx.Rollback(ctx))
			assert.Equal(t, before, committedAds(t, ctx, control))
		})
	}
}

func waitForAdQuery(t *testing.T, ctx context.Context, tx pgx.Tx, wantBlocked bool) {
	t.Helper()
	const query = `
		SELECT EXISTS (
			SELECT 1 FROM pg_locks
			WHERE database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND relation = 'ads'::regclass AND locktype = 'relation' AND NOT granted
			  AND pg_backend_pid() = ANY(pg_blocking_pids(pid))
		)`
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var blocked bool
		require.NoError(t, tx.QueryRow(ctx, query).Scan(&blocked), "waiting for blocked=%t", wantBlocked)
		if blocked == wantBlocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for blocked=%t", wantBlocked)
		case <-tick.C:
		}
	}
}

// Check the DSN before registering subtests so the parent reports a skip too.
func deleteTestConfig(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	dsn := os.Getenv("ADS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ADS_TEST_DATABASE_URL to run the PostgreSQL integration test")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	return cfg
}

// Writes must be visible across pooled connections, so each test owns one schema.
func newDeleteTestStore(t *testing.T, ctx context.Context, base *pgx.ConnConfig) (*postgres.DAO, *pgx.Conn) {
	t.Helper()
	schema := pgx.Identifier{"delete_ad_" + rand.Text()}.Sanitize()
	cfg := base.Copy()
	cfg.RuntimeParams["search_path"] = schema
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "CREATE SCHEMA "+schema)
	if err != nil {
		_ = conn.Close(context.Background())
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, conn.Close(cleanup))

		// A canceled lock query can invalidate the control connection.
		// Drop only our successfully created schema using a fresh session.
		drop, err := pgx.ConnectConfig(cleanup, cfg)
		require.NoError(t, err)
		defer func() { assert.NoError(t, drop.Close(cleanup)) }()
		_, err = drop.Exec(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		assert.NoError(t, err)
	})

	migration, err := os.ReadFile("dao/postgres/migrations/001_create_tables.sql")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, string(migration))
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO ads (id, title, price_cents, photo_url, user_id) VALUES
		(1, 'chair', 100, '', 'aaaaaaaa-0000-0000-0000-000000000001'),
		(2, 'sofa', 200, '', 'bbbbbbbb-0000-0000-0000-000000000002'),
		(4294967297, 'bike', 300, '', 'aaaaaaaa-0000-0000-0000-000000000001')`)
	require.NoError(t, err)

	connStr := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(connStr) })
	store, err := postgres.New(ctx, connStr)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	return store, conn
}
