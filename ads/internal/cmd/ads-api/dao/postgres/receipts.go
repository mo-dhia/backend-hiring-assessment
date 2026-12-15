package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

// ReserveImport serializes concurrent claims on the owner's key. The separate
// SELECT sees the winner's commit under READ COMMITTED, even after a wait.
func (d *DAO) ReserveImport(ctx context.Context, b dao.ImportBatch) ([]domain.AdID, error) {
	if d.tx == nil {
		return nil, errors.New("import requires a transaction")
	}
	const reserve = `INSERT INTO import_receipts (owner_id,key_hash,request_hash,item_count)
 VALUES ($1::uuid,$2,$3,$4) ON CONFLICT DO NOTHING RETURNING true`
	var claimed bool
	err := d.tx.QueryRowContext(ctx, reserve, string(b.Owner), b.KeyHash[:], b.RequestHash[:], b.Count).Scan(&claimed)
	if err == nil && claimed {
		return nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		if err == nil {
			return nil, dao.ErrBadReceipt
		}
		return nil, fmt.Errorf("reserve import: %w", writeError(ctx, err))
	}

	const lookup = `SELECT request_hash, item_count, ad_ids,
 COALESCE(result_hash = import_result_v1(owner_id,key_hash,request_hash,item_count,completed_at,ad_ids), false)
 FROM import_receipts WHERE owner_id=$1::uuid AND key_hash=$2 FOR SHARE`
	var hash, raw []byte
	var count int
	var intact bool
	err = d.tx.QueryRowContext(ctx, lookup, string(b.Owner), b.KeyHash[:]).Scan(&hash, &count, &raw, &intact)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, dao.ErrBadReceipt
	}
	if err != nil {
		return nil, fmt.Errorf("read import: %w", writeError(ctx, err))
	}

	// Validate against the stored metadata first. A damaged request digest
	// must never tell the caller to resolve an ordinary key conflict.
	var ids []domain.AdID
	if !intact || len(hash) != len(b.RequestHash) || json.Unmarshal(raw, &ids) != nil || ids == nil || len(ids) != count {
		return nil, dao.ErrBadReceipt
	}
	seen := make(map[domain.AdID]bool, count)
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return nil, dao.ErrBadReceipt
		}
		seen[id] = true
	}
	if !bytes.Equal(hash, b.RequestHash[:]) || b.Count != count {
		return nil, dao.ErrImportConflict
	}
	return ids, nil
}

// CompleteImport saves the ordered result in the same transaction as the ads.
func (d *DAO) CompleteImport(ctx context.Context, b dao.ImportBatch, ids []domain.AdID) error {
	if d.tx == nil {
		return errors.New("import requires a transaction")
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	const complete = `UPDATE import_receipts SET ad_ids=$4::jsonb,completed_at=statement_timestamp(),
 result_hash=import_result_v1(owner_id,key_hash,request_hash,item_count,statement_timestamp(),$4::jsonb)
 WHERE owner_id=$1::uuid AND key_hash=$2 AND request_hash=$3 AND completed_at IS NULL`
	result, err := d.tx.ExecContext(ctx, complete, string(b.Owner), b.KeyHash[:], b.RequestHash[:], raw)
	if err != nil {
		return fmt.Errorf("complete import: %w", writeError(ctx, err))
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify import: %w", writeError(ctx, err))
	}
	if n != 1 {
		return dao.ErrBadReceipt
	}
	return nil
}
