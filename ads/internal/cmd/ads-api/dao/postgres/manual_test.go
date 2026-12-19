package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
)

func TestWriteErrors(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, err := range []error{driver.ErrBadConn, sql.ErrTxDone} {
		require.ErrorIs(t, writeError(canceled, err), dao.ErrBusy)
		require.NotErrorIs(t, writeError(t.Context(), err), dao.ErrBusy)
		require.NotErrorIs(t, lockError(err), dao.ErrBusy)
	}
	require.NotErrorIs(t, writeError(canceled, &pgconn.PgError{Code: "42P01"}), dao.ErrBusy)
	require.ErrorIs(t, lockError(&pgconn.PgError{Code: "55P03"}), dao.ErrBusy)
}
