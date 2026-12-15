package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/usecase"
)

// Separate the pool from the transaction so an accidental pool write fails.
type batchPool struct {
	dao.DAO
	tx  *batchTx
	err error
}

func (p batchPool) Begin(ctx context.Context) (dao.Tx, error) {
	if ctx != p.tx.ctx {
		panic("changed transaction context")
	}
	return p.tx, p.err
}

type batchTx struct {
	dao.Tx
	ctx                   context.Context
	history               []string
	inserted              []dao.CreateAdRequest
	insertErr, commitErr  error
	afterInsert, atCommit func()
}

func (tx *batchTx) CreateAd(ctx context.Context, r dao.CreateAdRequest) (domain.AdID, error) {
	if tx.ctx != ctx {
		panic("changed insert context")
	}
	tx.history = append(tx.history, "insert")
	tx.inserted = append(tx.inserted, r)
	if len(tx.inserted) == 2 {
		if tx.afterInsert != nil {
			tx.afterInsert()
		}
		if tx.insertErr != nil {
			return 0, tx.insertErr
		}
	}
	return domain.AdID(10 - len(tx.inserted)), nil
}
func (tx *batchTx) Commit() error {
	tx.history = append(tx.history, "commit")
	if tx.atCommit != nil {
		tx.atCommit()
	}
	return tx.commitErr
}
func (tx *batchTx) Rollback() error { tx.history = append(tx.history, "rollback"); return nil }

func TestImportAds(t *testing.T) {
	boom := errors.New("storage")
	busy := usecase.ErrImportBusy
	lock := fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "55P03"})
	req := usecase.ImportAdsRequest{OwnerID: "owner", Ads: []usecase.ImportItem{{Title: "x", PriceCents: -1, PhotoURL: "p"}, {Title: "y"}}}
	for _, tc := range []struct {
		name                        string
		begin, insert, commit, want error
		cancelAt                    string
	}{
		{name: "success"}, {name: "begin", begin: boom, want: boom},
		{name: "insert", insert: boom, want: boom}, {name: "insert timeout", insert: context.DeadlineExceeded, want: busy},
		{name: "insert lock", insert: lock, want: busy},
		{name: "expired before commit", cancelAt: "insert", want: busy},
		{name: "unknown commit", commit: boom, want: boom},
		{name: "ambiguous deadline", commit: context.DeadlineExceeded, want: context.DeadlineExceeded, cancelAt: "commit"},
		{name: "confirmed lock", commit: lock, want: busy, cancelAt: "commit"},
		{name: "successful late answer", cancelAt: "commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tx := &batchTx{ctx: ctx, insertErr: tc.insert, commitErr: tc.commit}
			if tc.cancelAt == "insert" {
				tx.afterInsert = cancel
			}
			if tc.cancelAt == "commit" {
				tx.atCommit = cancel
			}
			save := usecase.NewImportAdsFunc(batchPool{tx: tx, err: tc.begin})
			input := req
			if tc.insert != nil {
				input.Ads = append(input.Ads, usecase.ImportItem{Title: "never reached"})
			}
			ids, err := save(ctx, input)
			require.ErrorIs(t, err, tc.want)
			if tc.want == nil {
				require.Equal(t, []domain.AdID{9, 8}, ids)
			} else {
				require.Nil(t, ids)
			}
			if tc.begin != nil {
				require.Empty(t, tx.history)
				return
			}
			require.Equal(t, []dao.CreateAdRequest{{OwnerID: "owner", Title: "x", PriceCents: -1, PhotoURL: "p"}, {OwnerID: "owner", Title: "y"}}, tx.inserted)
			if tc.insert != nil || tc.cancelAt == "insert" {
				require.Equal(t, []string{"insert", "insert", "rollback"}, tx.history)
			} else {
				require.Equal(t, []string{"insert", "insert", "commit", "rollback"}, tx.history)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	save := usecase.NewImportAdsFunc(nil)
	_, err := save(ctx, req)
	require.ErrorIs(t, err, busy)
	ids, err := save(t.Context(), usecase.ImportAdsRequest{})
	require.NoError(t, err)
	require.Equal(t, []domain.AdID{}, ids)
}
