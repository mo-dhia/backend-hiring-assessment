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

5. Verify rows, receipt indexes and `SELECT opens_at FROM manual_quota_start`. Run `docker compose up -d --build --wait`. The default stack is read-only. [Configure the issuer](README.md#enabling-writes) before checking a known import replay and the manual quota. For a scheduled pause compare `Retry-After` against `opens_at`. A one-second verification failure does not establish a pause. Check reads before opening traffic. A healthy process can still lack a migration. During rollback keep all UUID-header writers fenced, even those that record publications and honor receipts. Reconcile uncertain commits before reopening.

## Capacity and failure handling

These are per-process starting limits for a read-heavy workload. Size them against measured traffic and connection budgets across replicas.

| Resource | Limit | Reason |
| --- | --- | --- |
| PostgreSQL | 10 open, 5 idle, one-hour lifetime | Keep a small reusable pool per process. |
| Token verification | 16 checks, one second each | Verify before granting any write capacity. |
| Manual posts | 3 active owners, one request per owner | A busy seller cannot take all local manual slots. Other replicas serialize on a transaction lock with a three-second timeout per lock. |
| Imports | 8 uploads, 2 transactions | Bound buffered batches and database work. Each POST has a 1 MiB limit and a ten-second budget. |
| Deletes | 2 calls, two seconds each | Share the deadline between checking the end of the stream and accessing storage. |
| Seller lookups | 64 concurrent, 250 ms default | Degrade to a missing name instead of queuing. Set `IDENTITY_TIMEOUT` to a positive Go duration, capped at two seconds. |

The seven write slots normally leave three connections for reads. Canceled transactions may still be rolling back. The pool has no strict read reservation. Check pool waits, locks and tail latency during load tests. A deadline cannot undo a commit already sent to PostgreSQL.

Manual publication time is recorded in the transaction after inserting the ad. A delayed commit shortens the interval from visibility to expiry. For example, an event recorded at noon and visible at 12:02 expires at noon the next day. Confirm these semantics before rollout. A requirement based on visibility would need a different clock and recovery design.

`GET /health` is liveness only. Check database access and schema readiness separately. Allow up to 11 seconds for a POST and three seconds for DELETE including verification. The server allows five seconds after a termination signal, shorter than a full POST budget. Monitor `500`, `503`, quota refusals and missing seller names. Optional warnings are rate limited. Keep stderr flowing and restrict access to panic logs. Redact authorization headers, `access_token` query parameters, keys, payloads and `ADS_AUTH_CLIENT_SECRET`.

Watch `400` rates for GET and HEAD on `/ads`. The stricter parsing introduced in 1.7.1 still applies. In 2.0.0 a malformed query containing `access_token` can also fail before a redirect to the list. Check [query encoding](README.md#filter-the-list), including tracking links. Pause the rollout if clients are affected. Reverting the stricter parsing can silently broaden a search again.

## Data retention and deployment

No automatic cleanup runs. After verifying backups, clock sync and outstanding retries, an operator can run [receipt cleanup](internal/cmd/ads-api/dao/postgres/expire_receipts.sql) with imports paused and [publication cleanup](internal/cmd/ads-api/dao/postgres/expire_manual_publications.sql) separately. Each pass removes at most 500 unlocked rows. Receipts must be intact and older than 192 hours. Publication events must be older than 48 hours. Review retention and erasure requirements before scheduling either.

Compose uses local credentials. For production use least-privilege database access, TLS and managed secrets. Size ingress limits for slow uploads. The list endpoint is unbounded. Agree on a stable cursor, page size and literal versus pattern matching with clients before changing it. A silent limit could hide ads from existing consumers.

## Issuer requirements

Use a different trusted issuer for each environment. The API makes a
direct [OAuth introspection](https://www.rfc-editor.org/rfc/rfc7662)
form POST with client HTTP Basic authentication. Allow direct egress and
install trusted roots. Each check opens a fresh HTTP/1.1 connection with
TLS 1.2 or later. No proxy, redirects, cookies, compression, automatic
retries or cached verdicts. Allow for a handshake on every write.

Require HTTP/1.1 `200` with a positive fixed `Content-Length`, a single
`application/json` content type, optional UTF-8 charset and no content
encoding. Chunked replies are incompatible. The response head, including
informational replies, and body each have a separate 16 KiB limit.
This profile requires more than the basic introspection standard.

- Return one UTF-8 JSON object with boolean `active`. Inactive means
  refusal. Missing `active`, duplicate top-level keys, case variants of
  protected names and wrongly typed active claims make the reply unusable.
- For active grants, `iss` must match exactly and `aud` must equal
  `ads-api` or include it in a string array. Require `token_type` Bearer
  and a stable, nonzero, lowercase hyphenated UUID in `sub`.
- Supply integer Unix seconds for `exp` and optional `nbf`. Verification
  must finish before expiry and at or after the start time, without skew
  allowance. Keep clock differences below one second and monitor drift.
- Use space-separated, case-sensitive OAuth `scope` values. Missing or
  empty scope gives `403`. Invalid syntax or a non-string gives `503`.
- Issue user access tokens only. If present, `token_use` must be `access`
  or `access_token`. A `client_credentials` grant or `cnf` object is
  refused. Identity must exclude service, refresh, ID and proof-bound
  tokens even when these optional fields are absent.

Missing identity evidence can cause `401`. An unusable response can
cause `503` even when the provider reports success. Verification shares
16 slots across writes per process. It has a one-second budget before
a separate ten seconds for POST or two seconds for DELETE. Earlier caller deadlines win.
A revocation affects future checks. An admitted write can still complete.

## Operating authenticated writes

The API samples warnings for unavailable or timed-out verification,
invalid replies and full verification capacity. Each category allows
one pending warning and waits a minute after it finishes. Warnings can
be dropped. A timeout can reflect the caller's shorter deadline. Keep
read readiness independent of the issuer and probe writes separately.

Before enabling production writes, complete these checks.

1. Identity must verify the issuer profile in staging, including the
   token size, subject stability, entitlements and credential rotation.
   Agree and test revocation on every replica, targeting five seconds
   from acknowledgement. Use a trusted, protocol-compliant issuer.
2. Platform must protect every hop with TLS or an isolated protected
   link behind TLS termination. Strip untrusted identity headers, reject
   ambiguous framing, redact headers, URLs and request data in all logs,
   and test timeouts, upload limits, rate limits and overload protection.
   Agree capacity and read p95, p99 and error budgets under representative
   load, including issuer loss and recovery.
3. Ads must add aggregate metrics distinguishing connection failures,
   timeouts, invalid replies, verifier saturation and write limits.
   Platform and Identity must validate alerts against controlled failures,
   including healthy provider responses with unusable grants. Watch
   unexpected `401`, `403`, `503`, disabled startup and latency changes.
4. Product and Identity must reconcile legacy ownership, import receipts
   and quota history before linking accounts. Matching a UUID alone
   cannot establish who made an old request. Rehearse backup and restore.
   No new credentials or claims are persisted by Ads. Security and Privacy
   must decide audit identifiers, access, retention and erasure for
   imports and deletes. There is no per-client audit trail here.

## Switching clients and rolling back

Ads API version 2.0.0 changes write authorization. It keeps the existing
paths, `price_cents` and OpenAPI 3.0.3 format. The separate [price proposal](price-contract.md)
does not change these routes. Coordinate minimum versions and a scheduled
write freeze with Web, Mobile, Product and Operations. Require upgrades
before reopening. Never send bearer traffic to old servers.

Drain traffic for at least 11 seconds before SIGTERM and verify all
transactions and driver cleanup have finished. Five seconds of shutdown
grace cannot guarantee this. Isolate all legacy writers and resolve
uncertain outcomes. Keep normal traffic fenced during verification.

With Operations approval, use a designated test account through every
ingress and deployment group. Record the origin HTTP version without
credentials. Replay one keyed import and check ordered IDs, owner and
one stored copy. Create an ad, confirm another owner gets `404` and the
ad remains, then delete as the owner and verify `204` followed by `404`
on detail. Clean up the test data and account for the manual slot.
Schedule creation outside the upgrade pause.

Stop on a downgrade, missing protocol evidence, unexpected status, wrong
owner or state, suspected issuer compromise, data exposure or unusual
error rates or latency. Block writes, retain reads and investigate.
To roll back, clear all four settings and recreate the enforcing Ads
service. Check the startup warning and a write refusal. Keep legacy
writers isolated. Correct the cause and repeat the checks before reopening.
