package usecase_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	daomock "github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao/mock"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

func TestCreateAd(t *testing.T) {
	req := usecase.CreateAdRequest{
		Title: "mountain bike", PriceCents: 15000, PhotoURL: "https://example.com/bike.jpg",
		OwnerID: "aaaaaaaa-0000-0000-0000-000000000001",
	}
	checked := time.Now()
	busy := usecase.ManualDelay{Seconds: 1}
	lock := fmt.Errorf("locked: %w", &pgconn.PgError{Code: "55P03"})
	schema := fmt.Errorf("check manual quota: %w", &pgconn.PgError{Code: "42P01"})
	fault := errors.New("connection reset")
	for _, tc := range []struct {
		name, stop string
		err        error
		cancel     bool
		want       error
	}{
		{"nominal", "commit", nil, false, nil},
		{"canceled", "before", nil, true, busy},
		{"begin", "begin", fault, false, fault},
		{"begin deadline", "begin", fmt.Errorf("begin: %w", context.DeadlineExceeded), false, busy},
		{"quota deadline", "check", fmt.Errorf("check: %w", context.DeadlineExceeded), false, busy},
		{"lock", "check", lock, false, busy},
		{"schema", "check", schema, true, schema},
		{"automatic rollback", "check", fmt.Errorf("check: %w", sql.ErrTxDone), true, busy},
		{"unexpected rollback", "check", fmt.Errorf("check: %w", sql.ErrTxDone), false, sql.ErrTxDone},
		{"canceled connection", "create", fmt.Errorf("insert: %w", driver.ErrBadConn), true, busy},
		{"broken connection", "create", fmt.Errorf("insert: %w", driver.ErrBadConn), false, driver.ErrBadConn},
		{"full", "full", nil, true, usecase.ManualDelay{Seconds: 90, QuotaExceeded: true}},
		{"pause before quota", "pause", nil, true, usecase.ManualDelay{Seconds: 75}},
		{"canceled after check", "check", nil, true, busy},
		{"error from dao", "create", fault, false, fault},
		{"record", "record", fault, false, fault},
		{"clock", "record", dao.ErrPublicationClock, true, dao.ErrPublicationClock},
		{"canceled after record", "record", nil, true, busy},
		{"confirmed lock", "commit", lock, true, busy},
		{"lost confirmation", "commit", context.DeadlineExceeded, true, context.DeadlineExceeded},
		{"commit rejected", "commit", fault, false, fault},
		{"confirmed success", "commit", nil, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			db, tx := daomock.New(t), daomock.New(t)
			q := dao.ManualQuota{CheckedAt: checked}
			if tc.stop == "full" || tc.stop == "pause" {
				q.RetrySeconds = 90
			}
			if tc.stop == "pause" {
				q.PauseSeconds = 75
			}

			// The root store must never be used for transactional writes.
			var order []*mock.Call
			for _, phase := range []string{"begin", "check", "create", "record", "commit"} {
				if tc.stop == "before" {
					break
				}
				var call *mock.Call
				var err error
				if phase == tc.stop {
					err = tc.err
				}
				switch phase {
				case "begin":
					call = db.On("Begin", ctx).Return(err)
				case "check":
					call = tx.On("CheckManualQuota", ctx, req.OwnerID).Return(q, err)
				case "create":
					call = tx.On("CreateAd", ctx, dao.CreateAdRequest(req)).Return(domain.AdID(7), err)
				case "record":
					call = tx.On("RecordManualPublication", ctx, domain.AdID(7), req.OwnerID, checked).Return(err)
				case "commit":
					call = tx.On("Commit").Return(err)
				}
				order = append(order, call.Once())
				if phase == tc.stop || (phase == "check" && q.RetrySeconds > 0) {
					break
				}
			}
			if tc.cancel {
				if len(order) == 0 {
					cancel()
				} else {
					order[len(order)-1].Run(func(mock.Arguments) { cancel() })
				}
			}
			if len(order) > 1 {
				order = append(order, tx.On("Rollback").Return(nil).Once())
			}
			mock.InOrder(order...)
			got, err := usecase.NewCreateAdFunc(manualDB{db, tx})(ctx, req)
			if tc.want == nil {
				require.NoError(t, err)
				require.Equal(t, domain.AdID(7), got)
			} else {
				require.ErrorIs(t, err, tc.want)
				require.Zero(t, got)
			}
		})
	}
}

type manualDB struct {
	dao.DAO
	tx dao.Tx
}

func (d manualDB) Begin(ctx context.Context) (dao.Tx, error) {
	_, err := d.DAO.Begin(ctx)
	return d.tx, err
}
