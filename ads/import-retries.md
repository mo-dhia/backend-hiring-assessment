# Recovering a failed import

Suppose a seller imports a bike and a desk. The original handler could save the bike, fail on the desk and save the bike again on retry. A transaction fixes partial writes. It still leaves a second failure mode. If both rows commit and the response disappears, the seller cannot tell whether to resend.

## What ships

Every attempt requires `ads:import`, including a retry of an empty batch. A renewed token must identify the original owner. Forward imports and retries over HTTP/1.1 or later. An HTTP/1.0 proxy hop causes a `400` before the API checks the key.

[POST /ads/import](README.md#import-ads) commits a batch of up to 500 items in one transaction. With an `Idempotency-Key` the same transaction records the owner, key hash, digest of the ordered values and resulting IDs. A unique owner and key pair serializes competing attempts. A waiting caller can time out safely before creating another batch.

The digest uses decoded fields, so JSON whitespace and field order do not matter. Ad order and exact cents do. Matching retries return the original `201` and IDs, even after deletion. A different batch returns `409`. A damaged receipt returns `500` for investigation. Replaying a legacy receipt takes precedence over today's blank-ad rule.

Identical ads can be intentional. Treating equal content as a retry would lose listings. A queue would still need a way to recognize completed work.

## What clients should do

1. Before sending, durably save the owner, route, fresh random key, ordered payload and first attempt time for each batch. Split large files before sending. Each batch succeeds independently.
2. On `201` save one distinct positive ID per item, in order, together with completion. Preserve all integer digits. IDs can have gaps. An empty batch returns `{"ids":[]}`.
3. For a lost or incomplete response, `408`, `500` or `503`, retry only the uncertain batch with its original key and payload. Back off, respect `Retry-After` and stop on persistent errors. A conflict needs investigation. A later rejection cannot disprove an earlier commit.

The supported retry window is **seven days from first success**. A replay never extends it. Budget from the first send to allow for an unseen success and stop before the deadline. If time, identity, the original request or key support is uncertain, reconcile the source file with receipts and listings first. Unkeyed retries can duplicate ads. Never rekey uncertain work or delete matches based on content alone.

## Rollout and tests

Pause imports while installing [migration 003](operations.md#upgrade-an-existing-volume). Enable client retries only when every target preserves keys and uses the same receipt store. An older server can ignore a key and still return success. During rollback keep only servers that verify tokens and honor keys, or stop imports and reconcile. Drain older writers before relying on blank-ad rejection.

Start with one importer. Check duplicate reports, conflicts, errors and read latency. Stop on unexplained duplicates or missing receipts. Restore ads and receipts together.

The PostgreSQL tests cover [rollback, legacy receipts and 500 ordered IDs](internal/cmd/ads-api/import_integration_test.go), [simultaneous retries](internal/cmd/ads-api/import_capacity_test.go) and [lost commit replies](internal/cmd/ads-api/import_deadline_test.go). Before releasing a client, interrupt a real upload and restart the client after a lost acknowledgement. Confirm one published batch, the original IDs, a conflict on changed content and isolation between owners.
