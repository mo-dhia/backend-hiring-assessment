package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/auth"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/middleware"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/common/model"
)

func tokenVerifier(client *auth.Client, logger *slog.Logger) middleware.VerifyToken {
	if client == nil {
		logger.Warn("ad writes disabled until token verification is configured")
		return nil
	}
	return withDiagnostics(client.Introspect, logger)
}

func withDiagnostics(verify middleware.VerifyToken, logger *slog.Logger) middleware.VerifyToken {
	var provider, invalid, capacity authWarning
	return func(ctx context.Context, token string) (model.UserID, string, error) {
		id, scope, err := verify(ctx, token)
		switch err {
		case auth.ErrUnavailable:
			provider.emit(logger, "ad token verification unavailable or timed out")
		case auth.ErrInvalidResponse:
			invalid.emit(logger, "invalid ad token verification response")
		case auth.ErrCapacity:
			capacity.emit(logger, "ad token verification at capacity")
		}
		return id, scope, err
	}
}

// Each category has at most one pending log write. A blocked log sink
// must never delay a request or cause a queue of warnings.
type authWarning struct {
	mu   sync.Mutex
	last time.Time
}

func (w *authWarning) emit(logger *slog.Logger, message string) {
	if !w.mu.TryLock() {
		return
	}
	if time.Since(w.last) < time.Minute {
		w.mu.Unlock()
		return
	}
	go func() {
		defer w.mu.Unlock()
		logger.Warn(message)
		w.last = time.Now()
	}()
}
