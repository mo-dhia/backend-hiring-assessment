package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
)

type blockedReceiptLog struct {
	entered chan string
	release chan struct{}
}

func (l blockedReceiptLog) Write(b []byte) (int, error) {
	l.entered <- string(b)
	<-l.release
	return len(b), nil
}

func TestImportReceiptWarning(t *testing.T) {
	sink := blockedReceiptLog{make(chan string, 2), make(chan struct{})}
	defer close(sink.release)
	logger := slog.New(slog.NewJSONHandler(sink, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	w := &receiptWarnings{logger: logger}
	for _, err := range []error{nil, dao.ErrImportConflict, ErrImportBusy, context.DeadlineExceeded, errors.New("ordinary write failure")} {
		w.report(err)
		require.True(t, w.mu.TryLock(), "unexpected log for %v", err)
		w.mu.Unlock()
	}
	fault := fmt.Errorf("private owner/key, ad data: %w", dao.ErrBadReceipt)
	verify := func() {
		t.Helper()
		select {
		case line := <-sink.entered:
			require.JSONEq(t, `{"level":"ERROR","msg":"invalid import receipt"}`, line)
		case <-time.After(time.Second):
			t.Fatal("missing invalid receipt report")
		}
	}
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for range 64 {
			wg.Go(func() { w.report(fault) })
		}
		wg.Wait()
		close(done)
	}()
	verify()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked on log sink")
	}
	require.Empty(t, sink.entered)
	sink.release <- struct{}{}
	require.Eventually(t, func() bool {
		if !w.mu.TryLock() {
			return false
		}
		defer w.mu.Unlock()
		return !w.last.IsZero()
	}, time.Second, time.Millisecond)
	w.report(fault)
	require.True(t, w.mu.TryLock(), "cooldown should suppress duplicate report")
	w.last = time.Now().Add(-time.Minute)
	w.mu.Unlock()
	w.report(fault)
	verify()
}
