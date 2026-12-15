package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

const manualLockTimeout = `SELECT set_config('lock_timeout', '3s', true)
    WHERE current_setting('lock_timeout')::interval = interval '0'
       OR current_setting('lock_timeout')::interval > interval '3 seconds'`

// Canonicalize before hashing so every supported spelling locks the same owner.
// A hash collision only serializes callers. The lookup matches the full UUID.
const manualLock = `SELECT pg_advisory_xact_lock(hashtextextended('manual:' || $1::uuid::text, 0))`

// After acquiring the lock, a separate statement sees the previous writer's
// commit under READ COMMITTED and measures time after the wait. The fifth
// newest event determines when another publication is allowed, even after
// a clock correction or a backfill with more events than the current limit.
const manualQuota = `
    SELECT statement_timestamp(),
           greatest(0, ceil(extract(epoch FROM opens_at - statement_timestamp())))::bigint,
           coalesce((
               SELECT greatest(1, ceil(extract(epoch FROM
                   published_at + $2 * interval '1 hour' - statement_timestamp())))::bigint
               FROM manual_publications
               WHERE owner_id = $1::uuid
                 AND published_at > statement_timestamp() - $2 * interval '1 hour'
               ORDER BY published_at DESC
               OFFSET $3 LIMIT 1
           ), 0)
    FROM manual_quota_start WHERE singleton`

// CheckManualQuota serializes only manual creates and preserves a stricter server timeout.
func (d *DAO) CheckManualQuota(ctx context.Context, owner domain.UserID) (dao.ManualQuota, error) {
	var q dao.ManualQuota
	if d.tx == nil || !domain.ValidOwnerUUID(owner) {
		return q, errors.New("manual quota requires a transaction and a valid owner")
	}
	if _, err := d.tx.ExecContext(ctx, manualLockTimeout); err != nil {
		return q, fmt.Errorf("set manual lock timeout: %w", writeError(ctx, err))
	}
	if _, err := d.tx.ExecContext(ctx, manualLock, string(owner)); err != nil {
		return q, fmt.Errorf("lock publication owner: %w", writeError(ctx, err))
	}
	err := d.tx.QueryRowContext(ctx, manualQuota, string(owner), domain.ManualWindowHours, domain.ManualPublicationLimit-1).
		Scan(&q.CheckedAt, &q.PauseSeconds, &q.RetrySeconds)
	if err != nil {
		return dao.ManualQuota{}, fmt.Errorf("check manual quota: %w", writeError(ctx, err))
	}
	return q, nil
}

// A backward clock step could bring expired publications back into the window.
// Evaluate the stamp once and reject the transaction if the decision is stale.
const recordPublication = `
    WITH stamp AS MATERIALIZED (SELECT clock_timestamp() AS published_at)
    INSERT INTO manual_publications (ad_id, owner_id, published_at)
    SELECT $1, $2::uuid, published_at FROM stamp WHERE published_at >= $3`

// RecordManualPublication records a successful insert on the same transaction.
func (d *DAO) RecordManualPublication(ctx context.Context, id domain.AdID, owner domain.UserID, checkedAt time.Time) error {
	if d.tx == nil {
		return errors.New("manual publication requires a transaction")
	}
	if checkedAt.IsZero() {
		return dao.ErrPublicationClock
	}
	result, err := d.tx.ExecContext(ctx, recordPublication, int64(id), string(owner), checkedAt)
	if err != nil {
		return fmt.Errorf("record manual publication: %w", writeError(ctx, err))
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count manual publications: %w", writeError(ctx, err))
	}
	if n != 1 {
		return dao.ErrPublicationClock
	}
	return nil
}
