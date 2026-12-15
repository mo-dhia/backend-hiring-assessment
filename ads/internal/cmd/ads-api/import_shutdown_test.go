//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/httpserver"
)

func TestImportShutdownPostgres(t *testing.T) {
	const marker = "IMPORT_SHUTDOWN_PARENT"
	if os.Getenv(marker) == fmt.Sprint(os.Getppid()) {
		cfg := deleteTestConfig(t)
		cfg.RuntimeParams["search_path"] = os.Getenv("IMPORT_SCHEMA")
		cfg.RuntimeParams["application_name"] = "shutdown_" + fmt.Sprint(os.Getpid())
		t.Setenv("DATABASE_URL", stdlib.RegisterConnConfig(cfg))
		err := run(httpserver.Run)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "shut down gracefully")
		fmt.Println("shutdown grace elapsed")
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
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestImportShutdownPostgres$")
	cmd.Env = append(os.Environ(), marker+"="+fmt.Sprint(os.Getpid()), "IMPORT_SCHEMA="+f.db.Config().RuntimeParams["search_path"], "HTTP_ADDR="+addr)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	require.NoError(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	client := &http.Client{Timeout: 12 * time.Second}
	defer client.CloseIdleConnections()
	require.Eventually(t, func() bool {
		r, e := client.Get("http://" + addr + "/health")
		if e != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	}, 3*time.Second, 20*time.Millisecond)
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/ads/import", strings.NewReader(batchJSON))
	require.NoError(t, err)
	req.Header.Set("Authorization", batchOwner)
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
	f.router = Config{}.router(f.pool(f.db.Config().Copy()))
	ids := f.submit("shutdown", batchJSON, 201)
	f.checkBatch(ids)
	f.countReceipts(1)
	f.replay("shutdown", batchJSON, ids)
}
