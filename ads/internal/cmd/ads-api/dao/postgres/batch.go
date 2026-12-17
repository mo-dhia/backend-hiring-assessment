package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/domain"
)

// CreateAds inserts the batch in one round trip. RETURNING has no ordering
// guarantee, so pair each generated ID with its input position before insert.
func (d *DAO) CreateAds(ctx context.Context, owner domain.UserID, items []domain.AdContent) ([]domain.AdID, error) {
	if d.tx == nil {
		return nil, errors.New("batch insert requires a transaction")
	}
	const query = `
        WITH input AS MATERIALIZED (
            SELECT nextval('ads_id_seq') AS id, title, cents, photo, pos
            FROM unnest($1::text[], $2::bigint[], $3::text[]) WITH ORDINALITY
                AS a(title, cents, photo, pos)
        ), inserted AS (
            INSERT INTO ads (id, title, price_cents, photo_url, user_id)
            SELECT id, title, cents, photo, $4::uuid FROM input
            RETURNING id
        )
        SELECT id FROM inserted JOIN input USING (id) ORDER BY pos`
	titles := make([]string, len(items))
	prices := make([]int64, len(items))
	photos := make([]string, len(items))
	for i, a := range items {
		titles[i], prices[i], photos[i] = a.Title, a.PriceCents, a.PhotoURL
	}
	rows, err := d.tx.QueryContext(ctx, query, titles, prices, photos, string(owner))
	if err != nil {
		return nil, fmt.Errorf("insert batch: %w", writeError(ctx, err))
	}
	defer rows.Close()
	ids := make([]domain.AdID, 0, len(items))
	for rows.Next() {
		var id domain.AdID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, writeError(ctx, err)
	}
	if len(ids) != len(items) {
		return nil, errors.New("incomplete batch insert")
	}
	return ids, nil
}
