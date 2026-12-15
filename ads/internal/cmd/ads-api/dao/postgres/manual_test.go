package postgres

import (
	"database/sql"
	"regexp"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

func TestManualQuotaStore(t *testing.T) {
	ctx := t.Context()
	db, m := newMockDAO(t)
	owner := domain.UserID("bbbbbbbb-0000-0000-0000-000000000009")
	now := time.Now()
	_, err := db.CheckManualQuota(ctx, owner)
	require.Error(t, err)
	require.Error(t, db.RecordManualPublication(ctx, 1, owner, now))
	m.ExpectBegin()
	tx, err := db.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.CheckManualQuota(ctx, "bad owner")
	require.Error(t, err)
	locked := &pgconn.PgError{Code: "55P03"}
	ok := sqlmock.NewResult(0, 1)
	capWait := func() *sqlmock.ExpectedExec { return m.ExpectExec(regexp.QuoteMeta(manualLockTimeout)).WithoutArgs() }
	lock := func() *sqlmock.ExpectedExec {
		return m.ExpectExec(regexp.QuoteMeta(manualLock)).WithArgs(string(owner))
	}
	query := func() *sqlmock.ExpectedQuery {
		capWait().WillReturnResult(ok)
		lock().WillReturnResult(ok)
		return m.ExpectQuery(regexp.QuoteMeta(manualQuota)).WithArgs(string(owner), 24, 4)
	}
	capWait().WillReturnError(locked)
	_, err = tx.CheckManualQuota(ctx, owner)
	require.ErrorIs(t, err, locked)
	capWait().WillReturnResult(ok)
	lock().WillReturnError(locked)
	_, err = tx.CheckManualQuota(ctx, owner)
	require.ErrorIs(t, err, locked)
	query().WillReturnError(locked)
	_, err = tx.CheckManualQuota(ctx, owner)
	require.ErrorIs(t, err, locked)
	columns := []string{"at", "pause", "retry"}
	query().WillReturnRows(sqlmock.NewRows(columns))
	_, err = tx.CheckManualQuota(ctx, owner)
	require.ErrorIs(t, err, sql.ErrNoRows)
	query().WillReturnRows(sqlmock.NewRows(columns).AddRow(now, 23, 45))
	q, err := tx.CheckManualQuota(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, dao.ManualQuota{CheckedAt: now, PauseSeconds: 23, RetrySeconds: 45}, q)
	write := func() *sqlmock.ExpectedExec {
		return m.ExpectExec(regexp.QuoteMeta(recordPublication)).WithArgs(7, string(owner), now)
	}
	require.ErrorIs(t, tx.RecordManualPublication(ctx, 7, owner, time.Time{}), dao.ErrPublicationClock)
	write().WillReturnResult(sqlmock.NewErrorResult(locked))
	require.ErrorIs(t, tx.RecordManualPublication(ctx, 7, owner, now), locked)
	write().WillReturnError(locked)
	require.ErrorIs(t, tx.RecordManualPublication(ctx, 7, owner, now), locked)
	write().WillReturnResult(sqlmock.NewResult(0, 0))
	require.ErrorIs(t, tx.RecordManualPublication(ctx, 7, owner, now), dao.ErrPublicationClock)
	write().WillReturnResult(ok)
	require.NoError(t, tx.RecordManualPublication(ctx, 7, owner, now))
	m.ExpectRollback()
	require.NoError(t, tx.Rollback())
	require.NoError(t, m.ExpectationsWereMet())
}
