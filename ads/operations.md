# Running the Ads API

Use [the quick start](../README.md#try-it-locally) for a new database. A fresh installation starts counting manual posts immediately, even without sample rows. Existing PostgreSQL volumes skip initialization scripts. Check them before starting a new API.

## Upgrade an existing volume

These steps cover the stock PostgreSQL 16 Compose sample. Use Python 3 and Compose v2 from the repository root. Keep the same project name, Docker context and working directory. The database uses an anonymous volume. `docker compose down` can detach it.

1. Drain writes and stop all API replicas, workers and restarts. Keep the database running. Verify volumes and row counts against your records. Save the original volume name separately.

```sh
set -eu
docker compose stop ads-api
docker compose exec -T ads-database psql -X -U ads -d ads \
  -c 'SELECT count(*), max(id) FROM ads'
volume=$(python3 ads/upgrade.py capture)
printf '%s\n' "$volume"
```

2. Back up the database outside that volume. Verify a restore on an isolated instance, including sequences, receipts, publications and any scheduled opening time. If data or volume identity is uncertain, keep writers stopped. The [upgrade helper](upgrade.py) checks the target version and original volume across container replacement.

```sh
python3 ads/upgrade.py recreate "$volume"
docker compose exec -T ads-database psql -X -U ads -d ads \
  -c "SELECT to_regclass('public.import_receipts'), to_regclass('public.manual_publications')"
```

3. Verify the installed schemas against your migration record. Run **only missing steps**, in order. For a database without [003](internal/cmd/ads-api/dao/postgres/migrations/003_import_receipts.sql), run `python3 ads/upgrade.py migrate "$volume"`. If [004](internal/cmd/ads-api/dao/postgres/migrations/004_manual_publications.sql) is already installed, preserve its `opens_at` and history.

   Before installing 004, the quota command checks the stock receipt columns, primary key, completion index and result function signature. New imports reserve a key with three empty result fields. Completion needs the full timestamp precision for replay. On `missing or incompatible migration 003`, keep writers stopped, compare the schema with 003 and rehearse the repair on a restored copy. Preserve existing keys, timestamps and results. Dropping the table can turn a retry into a duplicate import.

   Review custom constraints, indexes, triggers, function bodies, permissions and stored data separately. The helper cannot certify a customized database.

4. For an older database missing 004, decide when the five-post limit starts. Surviving ads mix manual posts and imports, and deleted ads are missing.

   - **From cutover**, with Product agreement, run `python3 ads/upgrade.py quota "$volume" --start-now`. Deploy every enforcing writer together. The next five manual posts count immediately. Five earlier posts and five new ones could fall within the first day. After 24 hours the ledger covers the full window.
   - **Including the previous day**, prepare authoritative events or first record every manual post across all writers for a full day, retaining deletions. That preparation needs a separate deployment. Without reliable history, `python3 ads/upgrade.py quota "$volume"` keeps the conservative 24-hour pause. During it manual posts return `503` with the remaining delay. Reads, deletes and imports can resume.

5. Verify rows, receipt indexes and `SELECT opens_at FROM manual_quota_start`. Run `docker compose up -d --build --wait`. Check reads, a known import replay and quota behavior before opening traffic. A healthy process can still lack a migration. During rollback keep older writers fenced if they cannot record publications or honor receipts. Reconcile uncertain commits before reopening.

## Capacity and failure handling

These are per-process starting limits for a read-heavy workload. Size them against measured traffic and connection budgets across replicas.

| Resource | Limit | Reason |
| --- | --- | --- |
| PostgreSQL | 10 open, 5 idle, one-hour lifetime | Keep a small reusable pool per process. |
| Manual posts | 3 active owners, one request per owner | A busy seller cannot take all local manual slots. Other replicas serialize on a transaction lock with a three-second timeout per lock. |
| Imports | 8 uploads, 2 transactions | Bound buffered batches and database work. Each POST has a 1 MiB limit and a ten-second budget. |
| Deletes | 2 calls, two seconds each | Keep blocked row updates from consuming the pool. |
| Seller lookups | 64 concurrent, 250 ms default | Degrade to a missing name instead of queuing. Set `IDENTITY_TIMEOUT` to a positive Go duration, capped at two seconds. |

The seven write slots normally leave three connections for reads. Canceled transactions may still be rolling back. The pool has no strict read reservation. Check pool waits, locks and tail latency during load tests. A deadline cannot undo a commit already sent to PostgreSQL.

Manual publication time is recorded in the transaction after inserting the ad. A delayed commit shortens the interval from visibility to expiry. For example, an event recorded at noon and visible at 12:02 expires at noon the next day. Confirm these semantics before rollout. A requirement based on visibility would need a different clock and recovery design.

`GET /health` is liveness only. Check database access and schema readiness separately. Drain traffic before shutdown. The server allows five seconds after a termination signal, shorter than a full POST budget. Monitor `500`, `503`, quota refusals and missing seller names. Optional warnings are rate limited. Keep stderr flowing and restrict access to panic logs. Avoid logging keys, owner headers or payloads.

When rolling out 1.7.1, watch `400` rates for GET and HEAD on `/ads`. Check [query encoding](README.md#filter-the-list), including tracking links. Pause the rollout if clients are affected. Reverting the stricter parsing can silently broaden a search again.

## Data retention and deployment

No automatic cleanup runs. After verifying backups, clock sync and outstanding retries, an operator can run [receipt cleanup](internal/cmd/ads-api/dao/postgres/expire_receipts.sql) with imports paused and [publication cleanup](internal/cmd/ads-api/dao/postgres/expire_manual_publications.sql) separately. Each pass removes at most 500 unlocked rows. Receipts must be intact and older than 192 hours. Publication events must be older than 48 hours. Review retention and erasure requirements before scheduling either.

Compose uses local credentials. For production use verified identity, separate import permission, least-privilege database access, TLS and managed secrets. Size ingress limits for slow uploads. The list endpoint is unbounded. Agree on a stable cursor, page size and literal versus pattern matching with clients before changing it. A silent limit could hide ads from existing consumers.
