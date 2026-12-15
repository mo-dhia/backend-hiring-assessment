package postgres

import (
	"errors"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

func TestImportReceipt(t *testing.T) {
	ctx := t.Context()
	db, m := newMockDAO(t)
	b := dao.ImportBatch{Owner: "owner", Count: 2}
	_, err := db.ReserveImport(ctx, b)
	require.Error(t, err)
	ids := []domain.AdID{9, 8}
	require.Error(t, db.CompleteImport(ctx, b, ids))
	m.ExpectBegin()
	tx, err := db.Begin(ctx)
	require.NoError(t, err)
	reserve := func() *sqlmock.ExpectedQuery {
		return m.ExpectQuery("INSERT INTO import_receipts").WithArgs("owner", b.KeyHash[:], b.RequestHash[:], b.Count)
	}
	prior := func() *sqlmock.ExpectedQuery {
		reserve().WillReturnRows(sqlmock.NewRows([]string{"claimed"}))
		return m.ExpectQuery("SELECT request_hash").WithArgs("owner", b.KeyHash[:])
	}
	complete := func() *sqlmock.ExpectedExec {
		return m.ExpectExec("UPDATE import_receipts").WithArgs("owner", b.KeyHash[:], b.RequestHash[:], []byte("[9,8]"))
	}
	locked := &pgconn.PgError{Code: "55P03"}
	for _, failure := range []error{locked, errors.New("connection lost")} {
		reserve().WillReturnError(failure)
		_, err = tx.ReserveImport(ctx, b)
		require.ErrorIs(t, err, failure)
		prior().WillReturnError(failure)
		_, err = tx.ReserveImport(ctx, b)
		require.ErrorIs(t, err, failure)
		complete().WillReturnError(failure)
		require.ErrorIs(t, tx.CompleteImport(ctx, b, ids), failure)
	}
	for _, n := range []int64{0, 2} {
		complete().WillReturnResult(sqlmock.NewResult(0, n))
		require.ErrorIs(t, tx.CompleteImport(ctx, b, ids), dao.ErrBadReceipt)
	}
	rows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"request_hash", "item_count", "ad_ids", "intact"})
	}
	prior().WillReturnRows(rows())
	_, err = tx.ReserveImport(ctx, b)
	require.ErrorIs(t, err, dao.ErrBadReceipt)
	for _, raw := range []string{"", "null", "[]", "[9]", "[9,9]", "[1,null]", "[0,2]", "[-1,2]", "[1,9223372036854775808]", "[1.0,2]"} {
		prior().WillReturnRows(rows().AddRow(b.RequestHash[:], 2, []byte(raw), true))
		got, err := tx.ReserveImport(ctx, b)
		require.ErrorIs(t, err, dao.ErrBadReceipt, raw)
		require.Nil(t, got)
	}
	other := b.RequestHash
	other[0] = 1
	for _, tc := range []struct {
		hash   []byte
		intact bool
		want   error
	}{
		{other[:], false, dao.ErrBadReceipt}, {other[:2], true, dao.ErrBadReceipt}, {other[:], true, dao.ErrImportConflict}, {b.RequestHash[:], true, nil},
	} {
		prior().WillReturnRows(rows().AddRow(tc.hash, 2, []byte("[9,8]"), tc.intact))
		got, err := tx.ReserveImport(ctx, b)
		require.ErrorIs(t, err, tc.want)
		if tc.want == nil {
			require.Equal(t, ids, got)
		} else {
			require.Nil(t, got)
		}
	}
	// An empty array is a completed empty batch. SQL NULL is incomplete.
	b.Count = 0
	prior().WillReturnRows(rows().AddRow(b.RequestHash[:], 0, []byte("[]"), true))
	empty, err := tx.ReserveImport(ctx, b)
	require.NoError(t, err)
	require.Equal(t, []domain.AdID{}, empty)
	prior().WillReturnRows(rows().AddRow(b.RequestHash[:], 0, nil, false))
	missing, err := tx.ReserveImport(ctx, b)
	require.ErrorIs(t, err, dao.ErrBadReceipt)
	require.Nil(t, missing)
	m.ExpectRollback()
	require.NoError(t, tx.Rollback())
	require.NoError(t, m.ExpectationsWereMet())
}
