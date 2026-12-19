//go:build unix

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/httpserver"
)

const shutdownMarker = "IMPORT_SHUTDOWN_PARENT"

// Install the fixture's public certificate only in the child. macOS ignores
// SSL_CERT_FILE, so force Go's verifier there as well as on other Unix hosts.
func trustShutdownIssuer(t *testing.T) {
	t.Helper()
	der, err := base64.StdEncoding.DecodeString(os.Getenv("ADS_TEST_ISSUER_CERT"))
	require.NoError(t, err)
	issuer, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(issuer)
	x509.SetFallbackRoots(roots)

	// A certificate for the same host signed by a different key must fail.
	opts := x509.VerifyOptions{DNSName: "127.0.0.1"}
	_, err = issuer.Verify(opts)
	require.NoError(t, err)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: issuer.SerialNumber, Subject: issuer.Subject,
		NotBefore: issuer.NotBefore, NotAfter: issuer.NotAfter, IPAddresses: issuer.IPAddresses,
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	require.NoError(t, err)
	other, err := x509.ParseCertificate(raw)
	require.NoError(t, err)
	_, err = other.Verify(opts)
	require.ErrorAs(t, err, new(x509.UnknownAuthorityError))
}

func shutdownChild(t *testing.T, graceExpires bool) bool {
	if os.Getenv(shutdownMarker) != fmt.Sprint(os.Getppid()) {
		return false
	}
	trustShutdownIssuer(t)
	cfg := deleteTestConfig(t)
	cfg.RuntimeParams["search_path"] = os.Getenv("IMPORT_SCHEMA")
	cfg.RuntimeParams["application_name"] = "shutdown_" + fmt.Sprint(os.Getpid())
	t.Setenv("DATABASE_URL", stdlib.RegisterConnConfig(cfg))
	err := run(func(ctx context.Context, addr string, h http.Handler) error {
		if err := os.WriteFile(os.Getenv("ADS_TEST_READY"), []byte(t.Name()), 0600); err != nil {
			return err
		}
		return httpserver.Run(ctx, addr, h)
	})
	if graceExpires {
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "shut down gracefully")
		fmt.Println("shutdown grace elapsed")
	} else {
		require.NoError(t, err)
		fmt.Println("shutdown completed")
	}
	return true
}

func (f *importFixture) startServer(issuer *testIssuer) (context.Context, *exec.Cmd, *bytes.Buffer, *http.Client, string) {
	t := f.t
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	t.Cleanup(cancel)
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	selector := strings.ReplaceAll(regexp.QuoteMeta(t.Name()), "/", "$/^")
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+selector+"$")
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "ADS_AUTH_") && !strings.HasPrefix(entry, "SSL_CERT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, shutdownMarker+"="+fmt.Sprint(os.Getpid()), "IMPORT_SCHEMA="+f.db.Config().RuntimeParams["search_path"], "HTTP_ADDR="+addr,
		"ADS_TEST_READY="+ready, "ADS_TEST_ISSUER_CERT="+base64.StdEncoding.EncodeToString(issuer.server.Certificate().Raw),
		"GODEBUG="+os.Getenv("GODEBUG")+",x509usefallbackroots=1",
		"ADS_AUTH_INTROSPECTION_URL="+issuer.cfg.Endpoint, "ADS_AUTH_ISSUER="+issuer.cfg.Issuer,
		"ADS_AUTH_CLIENT_ID="+issuer.cfg.ClientID, "ADS_AUTH_CLIENT_SECRET="+issuer.cfg.ClientSecret)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	client := &http.Client{Timeout: 12 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	require.Eventually(t, func() bool {
		r, e := client.Get("http://" + addr + "/health")
		if e != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	}, 3*time.Second, 20*time.Millisecond)
	started, err := os.ReadFile(ready)
	require.NoError(t, err)
	require.Equal(t, t.Name(), string(started))
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/ads", strings.NewReader(manualBody))
	require.NoError(t, err)
	req.Header.Set("Authorization", f.owner)
	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, 401, resp.StatusCode)
	require.Equal(t, `Bearer realm="ads-api"`, resp.Header.Get("WWW-Authenticate"))
	require.Zero(t, issuer.calls.Load())
	return ctx, cmd, &output, client, addr
}

func TestImportShutdownPostgres(t *testing.T) {
	if shutdownChild(t, true) {
		return
	}
	f := setupImport(t)
	// Block only the second insert. Sequence advancement survives rollback.
	f.exec(`CREATE FUNCTION wait_for_second() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  IF NEW.title='desk' THEN PERFORM pg_advisory_xact_lock(TG_RELID::bigint); END IF;
  RETURN NEW;
 END $$;
 CREATE TRIGGER wait_second BEFORE INSERT ON ads FOR EACH ROW EXECUTE FUNCTION wait_for_second()`)
	tx := f.hold(`SELECT pg_advisory_xact_lock('ads'::regclass::oid::bigint)`)
	before := f.snapshot()
	issuer := newTestIssuer(t, f.owner)
	ctx, cmd, output, client, addr := f.startServer(issuer)
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/ads/import", strings.NewReader(batchJSON))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer importer")
	req.Header.Set("Idempotency-Key", "shutdown")
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		resp, e := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- e
	}()
	f.waiters(1)
	require.EqualValues(t, 1, issuer.calls.Load())
	var last int64
	require.NoError(t, f.db.QueryRow(f.ctx, "SELECT last_value FROM ads_id_seq").Scan(&last))
	require.Equal(t, firstGenerated+1, last)
	var backend int
	require.NoError(t, f.db.QueryRow(f.ctx, `SELECT pid FROM pg_stat_activity WHERE application_name=$1 AND pg_backend_pid()=ANY(pg_blocking_pids(pid))`, fmt.Sprintf("shutdown_%d", cmd.Process.Pid)).Scan(&backend))
	signaled := time.Now()
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	err = cmd.Wait()
	require.NoError(t, err, output.String())
	require.Contains(t, output.String(), "shutdown grace elapsed")
	require.GreaterOrEqual(t, time.Since(signaled), 5*time.Second)
	require.Less(t, time.Since(start), 10*time.Second)
	select {
	case err := <-done:
		require.Error(t, err)
		require.False(t, errors.Is(err, context.DeadlineExceeded))
	case <-time.After(time.Second):
		t.Fatal("client was still waiting after process exit")
	}
	// PostgreSQL may only notice a broken client when the statement resumes.
	require.NoError(t, tx.Rollback(f.ctx))
	require.Eventually(t, func() bool {
		var gone bool
		err := f.db.QueryRow(f.ctx, "SELECT NOT EXISTS(SELECT FROM pg_stat_activity WHERE pid=$1)", backend).Scan(&gone)
		return err == nil && gone
	}, 3*time.Second, 10*time.Millisecond)
	f.waiters(0)
	require.Equal(t, before, f.snapshot())
	f.router = Config{}.router(fixtureIdentity, f.pool(f.db.Config().Copy()))
	ids := f.submit("shutdown", batchJSON, 201)
	f.checkBatch(ids)
	f.countReceipts(1)
	f.replay("shutdown", batchJSON, ids)
}

func TestManualShutdownPostgres(t *testing.T) {
	if shutdownChild(t, false) {
		return
	}
	f := setupManual(t)
	tx := f.hold(ownerLock, f.owner)
	issuer := newTestIssuer(t, f.owner)
	ctx, cmd, output, client, addr := f.startServer(issuer)
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/ads", strings.NewReader(manualBody))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer manual")
	done := make(chan struct{})
	var result *http.Response
	var requestErr error
	start := time.Now()
	go func() {
		defer close(done)
		result, requestErr = client.Do(req)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
			if result != nil {
				result.Body.Close()
			}
		case <-time.After(3 * time.Second):
			t.Error("manual shutdown client still active")
		}
	})
	verdict := receive(t, issuer.answered)
	f.blocked(1)
	require.EqualValues(t, 1, issuer.calls.Load())
	t.Logf("verdict after %s, owner lock observed %s later", verdict.Sub(start), time.Since(verdict))
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return errors.Is(err, syscall.ECONNREFUSED)
	}, time.Second, 5*time.Millisecond, "listener still accepting after SIGTERM")
	require.NoError(t, tx.Rollback(f.ctx))
	require.Less(t, time.Since(verdict), 2*time.Second, "manual shutdown fixture exceeded lock budget")
	err = cmd.Wait()
	require.NoError(t, err, output.String())
	require.Contains(t, output.String(), "shutdown completed")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("no response after graceful shutdown")
	}
	require.NoError(t, requestErr)
	w := httptest.NewRecorder()
	for name, values := range result.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(result.StatusCode)
	_, err = io.Copy(w, result.Body)
	require.NoError(t, err)
	id := manualResult(t, w, 201)
	f.checkPublished(id, f.owner)
	require.Len(t, f.rows(), 1)
	require.Len(t, f.events(), 1)
	f.countReceipts(0)
	var available bool
	require.NoError(t, f.db.QueryRow(f.ctx, strings.Replace(ownerLock, "pg_advisory", "pg_try_advisory", 1), f.owner).Scan(&available))
	require.True(t, available, "manual owner lock survived shutdown")
}

func TestVerificationShutdownPostgres(t *testing.T) {
	for _, mode := range []string{"drain", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			if shutdownChild(t, false) {
				return
			}
			f := setupManual(t)
			issuer := newTestIssuer(t, f.owner)
			blocked := issuer.hold(t)
			ctx, cmd, output, client, addr := f.startServer(issuer)
			before := f.state() + f.sequence()
			req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/ads", strings.NewReader(manualBody))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer manual")
			type reply struct {
				w   *httptest.ResponseRecorder
				err error
			}
			done := make(chan reply, 1)
			start := time.Now()
			go func() {
				resp, err := client.Do(req)
				if err != nil {
					done <- reply{nil, err}
					return
				}
				defer resp.Body.Close()
				w := httptest.NewRecorder()
				for k, v := range resp.Header {
					w.Header()[k] = v
				}
				w.WriteHeader(resp.StatusCode)
				_, err = io.Copy(w, resp.Body)
				done <- reply{w, err}
			}()
			require.Equal(t, "manual", receive(t, blocked.entered))
			entered := time.Since(start)
			signaled := time.Now()
			require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
			require.Eventually(t, func() bool {
				c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
				if err == nil {
					c.Close()
				}
				return errors.Is(err, syscall.ECONNREFUSED)
			}, 500*time.Millisecond, 5*time.Millisecond)
			closed := time.Since(start)
			t.Logf("verification reached issuer after %s, listener closed after %s", entered, closed)
			require.Less(t, closed, 500*time.Millisecond, "shutdown fixture missed synchronization budget")
			if mode == "timeout" {
				receive(t, blocked.canceled)
				require.GreaterOrEqual(t, time.Since(start), time.Second)
			}
			blocked.resume()
			result := receive(t, done)
			require.NoError(t, result.err)
			require.Less(t, time.Since(signaled), 5*time.Second)
			if mode == "drain" {
				id := manualResult(t, result.w, 201)
				f.checkPublished(id, f.owner)
				require.Len(t, f.rows(), 1)
				require.Len(t, f.events(), 1)
				f.countReceipts(0)
			} else {
				require.EqualValues(t, 1, manualResult(t, result.w, 503))
				require.Equal(t, "no-store", result.w.Header().Get("Cache-Control"))
				require.Empty(t, result.w.Header().Values("WWW-Authenticate"))
			}
			// The race runtime can delay process exit after Run returns.
			err = cmd.Wait()
			require.NoError(t, err, output.String())
			require.Contains(t, output.String(), "shutdown completed")
			require.NotContains(t, output.String(), issuer.cfg.ClientSecret)
			require.NotContains(t, output.String(), "Bearer manual")
			require.EqualValues(t, 1, issuer.calls.Load())
			if mode == "timeout" {
				require.Equal(t, before, f.state()+f.sequence())
			}
		})
	}
}
