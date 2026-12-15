# How should we recover a failed import?

**Give each batch a stable retry key and commit it in one transaction.**
If a file stops halfway, recover the uncertain batch first.

The original handler saved each ad independently. If a seller uploaded a
bike and a desk and the desk failed, the bike was already live. A retry
could publish another bike. A transaction fixes this partial write.
But if both ads commit and the reply disappears, a retry can duplicate both.

## What the API does today

The [import endpoint](README.md#importing-ads) validates up to 500 ads
and 1 MiB per request. Upload and storage share ten seconds. Each batch
commits independently and bypasses the manual creation path.

Send an `Idempotency-Key` from the first request. A unique constraint on
owner and key hash serializes competing attempts. A waiting caller can
time out. The transaction saves both the ads and a receipt with a digest
of the decoded batch and its ordered IDs. Rollback leaves neither.

For **168 hours from the first success**, the same owner, key and ordered
values replay the original `201` and IDs, even after an ad is deleted.
Replay neither restores the ad nor extends the window. The API compares
decoded values, so whitespace outside strings is harmless. A one-cent change
or reordered distinct items gets `409`. A failed integrity check gives
`500`. A missing receipt or an unkeyed request can allow duplicates.

Content matching would reject intentional repeats. Skipping failures
leaves sellers guessing which rows to retry. A queue could help with
larger files, but workers still need receipts.

## How I would change the clients

1. **Save before sending.** One worker records each fixed batch's position,
   owner, fresh random key, exact request bytes, first send time and a
   deadline at most 168 hours later in durable storage. If only batch 2
   lost its reply, retry only batch 2 with the original key and bytes.
   Never split or rekey uncertain work.
2. **Check before every send.** Verify the route below, owner, key,
   original data and trusted time, including after restart or backoff.
   Persist the latest trusted time. Stop on clock rollback, missing state
   or insufficient delivery time before expiry. Disable hidden retries
   and redirects. The first success may have gone unseen.
3. **Save a complete result.** Parse cents and IDs losslessly. JavaScript
   can turn `9007199254740993` into `9007199254740992`. Keep exact decimal
   digits in local storage. Require a complete `201` with one distinct
   positive int64 ID per input, in order. IDs need not be consecutive.
   An accepted empty batch returns `{"ids":[]}`. Verify even a late reply
   against its original batch, then save the IDs and completion together
   and stop retrying. Treat invalid replies as uncertain.

On `408` the upload timed out. A lost reply or `500` may follow a commit.
For a protected batch, use bounded retries with backoff and jitter, honoring
`Retry-After` on `503`. Never extend the deadline. Stop on `409`, persistent
errors or conflicting evidence. Check [other rejection codes](README.md#retrying-a-batch)
before correcting input. A later rejection cannot rule out an earlier success.

**Reconcile first** if the key, original route or timing is uncertain,
or the window has closed. Have support compare owner, source records,
receipts and actual listings. Valid-looking IDs alone cannot prove a match.
Confirm duplicates with the seller before any audited repair. Never delete
listings just because their contents match.

## How I would roll this out

Operations should [pause imports and upgrade every instance](README.md#rolling-out-retries)
with migration 003. An old server can ignore a key and return `201`.
Upgrading later cannot recover that missing receipt.

Give enrolled clients a dedicated gateway route and a short-lived go-ahead
from operations. Require verified identity, match the owner and key through
to the backend, reject missing keys and block direct or legacy fallback.
These are proposed controls. The sample trusts an owner header.

Open only after checking every target against one consistent receipt store.
Clients check permission at dispatch. Bind each attempt to a verified
backend and receipt store. After any queue wait, the gateway must still
hold a valid route to that exact pair and enough time to finish. Reject
stale work before forwarding. Never silently reroute it on failover.

On expiry, deployment, failover or rollback, close access, invalidate
queued work and drain in-flight writes before switching targets. Recheck
compatibility and receipt history before reopening. Roll forward or stay
offline if rollback loses receipt support. Reconcile any attempt that
may have reached an older server.

Canary one client group. Track failures, conflicts, replays, duplicate
reports and read latency without recording keys or bodies. Stop on
unexpected duplicates, missing receipts or a sustained error increase.
Back up and restore ads and receipts together. Pause imports for cleanup.
Intact unlocked receipts older than 192 hours can be removed. Keep clock
uncertainty and delivery delays well inside the 24-hour buffer. Suspend
retries and cleanup if time is unreliable.

## How to verify it

Use a [disposable PostgreSQL database](README.md#postgresql-tests).
From the repository root, run the [import tests](internal/cmd/ads-api/import_integration_test.go).

```sh
go test -v -count=1 -run '^TestImportAdsPostgres$' ./ads/internal/cmd/ads-api
```

Check for a pass on `retry_window`. It verifies exact replay just before
168 hours, a conflict for changed cents, unchanged SQL state, and cleanup
on either side of 192 hours. It deliberately demonstrates that resubmission
after cleanup can create a second pair of ads. Other cases reject a second
row or the commit and verify that no partial batch survives.

Before enabling clients, I would also run these acceptance checks.

| Scenario | Required outcome |
| --- | --- |
| Lose the first reply, switch replicas and race two retries | One batch and receipt in SQL. Successful replays return the same ordered IDs. |
| Truncate a `201` or return missing, duplicate or invalid IDs | No completion checkpoint. Preserve the original attempt and deadline. |
| Deliver a valid `201` after expiry | Save the verified result once. Restart the client and confirm no resend or deadline extension. |
| Crash before saving a replay on day six, then restart | Exact cents and IDs above JavaScript's safe range survive recovery. Match each position to SQL. No new rows or deadline extension. |
| Roll the clock back before dispatch, change accounts, reach expiry or wait past it on `503` | No outbound write. Reconcile the batch. |
| Queue a request after admission, then change the backend or store before forwarding | Release the queue. Assert zero upstream requests and unchanged ads and receipts, even if a replacement is healthy. |
| Strip the key, mix old and new servers, remove 003, roll back or lose history on restore | Block first sends and retries before they reach the API. No ad or receipt changes. Reconcile unverified old attempts even after repair. |
