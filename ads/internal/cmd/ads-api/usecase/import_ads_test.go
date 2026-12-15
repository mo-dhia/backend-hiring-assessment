package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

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
	return p.tx, p.err
}

type batchTx struct {
	dao.Tx
	batch                   dao.ImportBatch
	prior, result           []domain.AdID
	reserveErr, completeErr error
	history                 []string
	inserted                []domain.AdContent
	insertErr, commitErr    error
	afterInsert, atCommit   func()
	onReceiptError          context.CancelFunc
}

func (tx *batchTx) ReserveImport(ctx context.Context, b dao.ImportBatch) ([]domain.AdID, error) {
	tx.batch = b
	tx.history = append(tx.history, "reserve")
	if tx.reserveErr != nil && tx.onReceiptError != nil {
		tx.onReceiptError()
	}
	return tx.prior, tx.reserveErr
}
func (tx *batchTx) CompleteImport(ctx context.Context, b dao.ImportBatch, ids []domain.AdID) error {
	if b != tx.batch {
		panic("changed import")
	}
	tx.result = ids
	tx.history = append(tx.history, "complete")
	if tx.completeErr != nil && tx.onReceiptError != nil {
		tx.onReceiptError()
	}
	return tx.completeErr
}
func (tx *batchTx) CreateAds(ctx context.Context, owner domain.UserID, items []domain.AdContent) ([]domain.AdID, error) {
	tx.history = append(tx.history, "insert")
	tx.inserted = items
	if tx.afterInsert != nil {
		tx.afterInsert()
	}
	return []domain.AdID{9, 8}, tx.insertErr
}
func (tx *batchTx) Commit() error {
	tx.history = append(tx.history, "commit")
	if tx.atCommit != nil {
		tx.atCommit()
	}
	return tx.commitErr
}
func (tx *batchTx) Rollback() error { tx.history = append(tx.history, "rollback"); return nil }

type receiptLog chan string

func (l receiptLog) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}

func TestImportAds(t *testing.T) {
	boom := errors.New("storage")
	busy := usecase.ErrImportBusy
	lock := fmt.Errorf("wrapped: %w", dao.ErrBusy)
	req := usecase.ImportAdsRequest{OwnerID: "owner", Ads: []domain.AdContent{{Title: "x", PriceCents: -1, PhotoURL: "p"}, {Title: "y"}}}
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
			tx := &batchTx{insertErr: tc.insert, commitErr: tc.commit}
			if tc.cancelAt == "insert" {
				tx.afterInsert = cancel
			}
			if tc.cancelAt == "commit" {
				tx.atCommit = cancel
			}
			save := usecase.NewImportAdsFunc(batchPool{tx: tx, err: tc.begin}, slog.Default())
			ids, err := save(ctx, req)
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
			require.Equal(t, req.Ads, tx.inserted)
			if tc.insert != nil || tc.cancelAt == "insert" {
				require.Equal(t, []string{"insert", "rollback"}, tx.history)
			} else {
				require.Equal(t, []string{"insert", "commit", "rollback"}, tx.history)
			}
		})
	}
	keyed := req
	keyed.Key = "v1"
	for _, tc := range []struct {
		name                    string
		reserve, complete, want error
		prior                   []domain.AdID
	}{
		{name: "save"}, {name: "replay", prior: []domain.AdID{11, 12}},
		{name: "conflict", reserve: dao.ErrImportConflict, want: dao.ErrImportConflict},
		{name: "corrupt prior result", reserve: fmt.Errorf("read: %w", dao.ErrBadReceipt), want: dao.ErrBadReceipt},
		{name: "corrupt completion", complete: dao.ErrBadReceipt, want: dao.ErrBadReceipt},
		{name: "read failure", reserve: boom, want: boom},
		{name: "claim lock", reserve: lock, want: busy},
		{name: "completion failed", complete: boom, want: boom},
		{name: "completion lock", complete: lock, want: busy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tx := &batchTx{prior: tc.prior, reserveErr: tc.reserve, completeErr: tc.complete}
			if tc.want == dao.ErrBadReceipt || tc.want == dao.ErrImportConflict {
				tx.onReceiptError = cancel
			}
			events := make(receiptLog, 1)
			logger := slog.New(slog.NewJSONHandler(events, nil))
			ids, err := usecase.NewImportAdsFunc(batchPool{tx: tx}, logger)(ctx, keyed)
			if tx.onReceiptError != nil {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
			}
			if tc.want == dao.ErrBadReceipt {
				select {
				case event := <-events:
					require.Contains(t, event, "invalid import receipt")
				case <-time.After(time.Second):
					t.Fatal("cancellation hid a damaged receipt")
				}
			}
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, "f01bc6cb91bc7f857ef85fd4af52370b8d5c26b858aed17ad340367a0d00d93f", fmt.Sprintf("%x", tx.batch.RequestHash))
			require.Equal(t, "3bfc269594ef649228e9a74bab00f042efc91d5acc6fbee31a382e80d42388fe", fmt.Sprintf("%x", tx.batch.KeyHash))
			require.Equal(t, keyed.OwnerID, tx.batch.Owner)
			require.Equal(t, 2, tx.batch.Count)
			if tc.want != nil {
				require.Nil(t, ids)
			}
			if tc.reserve != nil || tc.prior != nil {
				require.Equal(t, tc.prior, ids)
				require.Equal(t, []string{"reserve", "rollback"}, tx.history)
				return
			}
			require.Equal(t, []domain.AdID{9, 8}, tx.result)
			want := []string{"reserve", "insert", "complete"}
			if tc.complete == nil {
				want = append(want, "commit")
				require.Equal(t, tx.result, ids)
			}
			require.Equal(t, append(want, "rollback"), tx.history)
		})
	}
	// Moving a byte between fields or between adjacent items changes the batch.
	digest := func(items ...domain.AdContent) [32]byte {
		tx := &batchTx{prior: []domain.AdID{42}}
		input := keyed
		input.Ads = items
		_, err := usecase.NewImportAdsFunc(batchPool{tx: tx}, slog.Default())(t.Context(), input)
		require.NoError(t, err)
		return tx.batch.RequestHash
	}
	require.NotEqual(t, digest(domain.AdContent{Title: "ab", PhotoURL: "c"}),
		digest(domain.AdContent{Title: "a", PhotoURL: "bc"}))
	require.NotEqual(t, digest(domain.AdContent{PhotoURL: "ab"}, domain.AdContent{Title: "c"}),
		digest(domain.AdContent{PhotoURL: "a"}, domain.AdContent{Title: "bc"}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	save := usecase.NewImportAdsFunc(nil, slog.Default())
	_, err := save(ctx, req)
	require.ErrorIs(t, err, busy)
	ids, err := save(t.Context(), usecase.ImportAdsRequest{})
	require.NoError(t, err)
	require.Equal(t, []domain.AdID{}, ids)
}
