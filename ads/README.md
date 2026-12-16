# Ads API

[Look up an ad](#looking-up-an-ad) · [Post an ad](#creating-an-ad) · [Import ads](#importing-ads) ·
[Delete an ad](#deleting-an-ad) · [Run tests](#run-the-tests) ·
[OpenAPI reference](internal/cmd/ads-api/specs/openapi.yaml)

Send `GET`, `HEAD` and `DELETE` without a body. If you send one, the server
can reply without reading it and close the HTTP/1 connection. It also closes
the connection when it rejects an upload before reading the body.

## Filtering by price

To find ads priced between €50 and €100, send both bounds in whole cents.
An ad priced at either limit is included.

```sh
curl -fsS 'http://127.0.0.1:8080/ads?min_price_cents=5000&max_price_cents=10000'
```

Omit a bound, leave it empty or set it to zero to disable it. Two nonzero
bounds in reverse order give an empty list. Both filters accept signed 64-bit
integers, including negative values for compatibility. Fractions and numbers
outside that range return `400`. Keep prices as integers to preserve every cent.
See [the price proposal](price-contract.md) for client precision limits and
why a change of units needs a separate contract.

## Looking up an ad

`GET /ads/{adID}` returns one ad with a UTC timestamp. The API looks up the
seller using the ad's stored `user_id`. It never forwards your credentials.

After [launching the stack](../README.md#launching-the-stack) with a fresh database,
run `curl -fsS http://127.0.0.1:8080/ads/1`. The seed ad belongs to Bob.

```json
{
  "id": 1,
  "title": "Leather sofa #1",
  "price_cents": 25000,
  "photo_url": "https://example.com/photos/ad-1.jpg",
  "user_id": "00000000-0000-0000-0000-000000000002",
  "username": "bob",
  "created_at": "2024-06-01T02:00:00Z"
}
```

A successful `GET /ads/{adID}` always includes `username`. Normally it's the seller's
nickname, exactly as the user service returned it. You'll still get the ad
with `200` and `"username": null` if the seller is missing, the returned ID
doesn't match, the name is blank, the lookup fails or all lookup slots are
busy. Canceling the request stops the lookup.

`GET /ads` skips the user service. Each ad in the list has the six fields
shown above apart from `username`.

### Checking an ad with HEAD

`HEAD /ads/{adID}` returns the status and headers without a response body.
It runs the same handler as `GET`. When the ad exists, the request can use a
seller lookup slot and wait up to `IDENTITY_TIMEOUT` (250 ms by default). An
earlier caller deadline wins. If the user service times out or all slots are
busy, the API still returns `200`.

| Status | What happened |
| --- | --- |
| `200` | The ad exists. The seller's name may be unavailable. |
| `400` | The ID isn't a signed 64-bit integer. |
| `404` | There's no ad with this ID. |
| `500` | The database lookup failed. |

Both methods use one primary-key lookup for a valid ID. Invalid IDs, missing
ads and database failures skip the seller lookup. To check that the
API is running, use `GET /health`. It skips both lookups.

## Creating an ad

You can publish **five manual ads per owner in a rolling 24 hours**.
Send one JSON object to `POST /ads` with the owner's UUID in `Authorization`.
Include `title`, `price_cents` and `photo_url`. Empty strings and zero
are valid. See the [creation example](../README.md#api).

A `201` response such as `{"id":101}` confirms a new publication. Each
successful submission counts, including identical requests. Deleting an ad
does not give the slot back. Omit `Idempotency-Key` and disable automatic
retries for manual posts. The server ignores that key on this route, and
some clients may treat it as permission to resend the request.

All spellings of the same UUID share one limit across servers using the
same database. The sample trusts the `Authorization` header, so another
caller could use your allowance.

### When can I post again?

If five ads count, the next request returns `429`. For example, with
`Retry-After: 720`, wait at least 12 minutes and keep the draft. Another
request may take the next slot. A temporary `503` also includes a delay.
These responses have empty bodies and create no ad.

| Status | What to do |
| --- | --- |
| `401` | Supply a nonblank owner header. |
| `400` | Check the UUID and body. Include all three fields. Remove unknown fields, nulls, embedded NULs and trailing JSON. |
| `408` | The upload stalled. Resend the entire document. |
| `413` | Reduce the body to 1 MiB or less including whitespace. |
| `429` | Wait for a publication to leave the rolling window. |
| `503` | Wait one second for capacity, a lock or a pre-commit timeout. During an upgrade, wait for the remaining pause instead. Use the header in both cases. |
| `500` or lost reply | Check the owner's ads and reconcile with support before resending. The transaction may have committed. A retry can create a duplicate and consume another slot. |

When checking your listings after a lost reply, use the lowercase, hyphenated
UUID for `user_id`. The list filter compares the text exactly. A missing
listing alone cannot prove the request failed.

Only `429` and `503` include `Retry-After`. The delay is in whole seconds,
rounded up. A clock correction can extend it past 24 hours. Both POST
routes limit the upload to 1 MiB and share a ten-second budget between
upload and storage per request. An earlier caller deadline wins. On the
manual route the API validates a completed upload before checking capacity.
An upgrade pause takes precedence over an owner's remaining delay.
A confirmed storage failure, such as a missing quota table, still returns
`500` without retry advice if the caller's deadline expires at the same time.

### How the window works

Only committed manual posts count. PostgreSQL records publication time
after inserting the ad and before committing both rows. At noon UTC an
event from exactly noon UTC the previous day has expired. Later events
count, including any future stamps after a clock correction. The ad's
`created_at` is the transaction start, which can precede a lock wait.
Neither that field nor response delivery determines the quota.

A slow commit shortens the time an ad counts after it becomes visible.
For example, a two-minute commit delay could let six ads become visible
within 24 hours of the first commit. Before rollout, Product must accept
the recorded timestamp, deletion rule and upgrade pause in writing. If
the limit must start from committed visibility, hold the rollout.

## Importing ads

Imports never check or consume the manual allowance. They can still run
when an owner has used all five slots or manual posting is paused.

Send one JSON object to `POST /ads/import` with `Content-Type: application/json`.
The handler attempts to decode JSON even if that header is missing or different.
Put the owner's UUID in the `Authorization` header. The same owner applies
to every ad. Leave `user_id` out of the body and use whole euro cents for
`price_cents`.

```json
{
  "ads": [
    {"title": "Bike", "price_cents": 12000, "photo_url": "https://example.com/bike.jpg"},
    {"title": "Helmet", "price_cents": 1500, "photo_url": "https://example.com/helmet.jpg"}
  ]
}
```

On success, `201` returns the new IDs in the order you sent the ads.
For example, in `{"ids":[1,2]}`, ID 1 belongs to the bike and ID 2 to the helmet.

**Send at most 500 ads per request.** Split larger files into smaller
batches. The server saves each batch in one transaction. If a row fails,
none of that batch is published. Separate requests commit independently.

### Retrying a batch

For interrupted files and older clients, see [how to recover an import](import-retries.md).

Choose a fresh `Idempotency-Key` for each batch and save it with the
request. Use one header with 1 to 128 ASCII letters, digits, dots,
underscores or hyphens. On a fresh installation, run this twice with
the same key. Both responses should contain the same IDs.

```sh
curl -i http://127.0.0.1:8080/ads/import \
  -H 'Authorization: aaaaaaaa-0000-0000-0000-000000000001' \
  -H 'Idempotency-Key: catalog-42.batch-1' \
  -H 'Content-Type: application/json' \
  -d '{"ads":[{"title":"Bike","price_cents":12000,"photo_url":""}]}'
```

Upload and storage share ten seconds. A lost reply or a `500` can mean
the batch committed. For seven days from the first successful import,
repeat the same owner, key and batch. You get the original IDs in order,
even if someone has since deleted an ad. A retry never restores that ad.
The comparison uses decoded fields in ad order, so whitespace and
object field order do not matter. Keys are case sensitive.

**Without a key, check the saved ads before resending.** Resubmitting
can create duplicates. The same risk applies after the retry window.
Never recycle a key. The server does not retry imports for you.
`POST /ads` ignores this header.

| Status | What to check |
| --- | --- |
| `401` | The owner header was missing or blank. The API checks it before decoding the body. |
| `400` | Send a nonempty body. Check the key, owner UUID, syntax, field names and types. No ads were saved. |
| `408` | The upload took too long. |
| `409` | This owner already used the key for different ads. Compare the original request before taking any action. |
| `413` | Limit the upload to 1 MiB or split the batch. The 501st item takes priority over later input errors. |
| `500` | The outcome may be uncertain. Check for a completed batch. |
| `503` | The service is busy, the deadline expired before commit or a lock was unavailable. Wait at least the second specified by `Retry-After`. |

Before reading the body, the API checks the owner header, available
capacity, the key and the declared size, in that order.

Each process accepts eight simultaneous import uploads and admits at
most two import handlers to storage at once. Extra requests get
`503` immediately, even for an empty or malformed body. A request may
also get `503` if both slots fill while it uploads. A slow sender can tie
up an upload slot for ten seconds. Manual creation uses neither limit.

Send only one `ads` field. Repeating it, even with a change of case,
returns `400`.

The sample trusts the header. A nonempty batch with an invalid owner UUID
now returns `400`. An empty batch without a key accepts any nonblank owner
and returns `201` with `{"ids":[]}`. With a key, even an empty batch
requires a valid UUID and reserves the key. Anyone who can supply another
owner's UUID can reserve their keys or replay a known request. Restrict
access to trusted callers and rate limit uploads.

Send each field at most once. The decoder treats `Title` and `title` as
the same field. Check the array before submitting it.

- `{"ads":null}`, `{"ads":[]}`, `{}` and a JSON `null` body create no ads.
- `{"ads":[null]}` and `{"ads":[{}]}` each create **one ad** with empty
  strings and a zero price. Missing or null fields also use these defaults.

### Rolling out retries

New databases run [migration 003](internal/cmd/ads-api/dao/postgres/migrations/003_import_receipts.sql)
at first startup. Existing volumes need a separate upgrade. Keep keyed
imports off until the database and every server have been upgraded.
Without 003, keyed requests fail with `500`. Unkeyed imports still work.
Old servers ignore the header and can create duplicates.

1. Check clients for trailing JSON, repeated arrays, oversized batches
   and invalid owners. Reconcile earlier partial imports and back up ads.
2. Pause imports, including direct access to each instance. Check the
   schema, apply 003 once and deploy compatible servers. Reapplying 003
   fails because the table already exists. Do not reset the database.
3. Try one batch and replay it. Verify the same IDs and a single set
   of rows. Check large price filters, detail reads and owner-only
   deletion before restoring traffic. Watch latency, `503` and `500`
   responses. Stop on a mismatch or unexplained error increase.

Roll forward or stay offline if the previous version lacks the signed
price fix. Keep imports offline until every instance understands the
same receipt format. Shutdown allows five seconds, so interrupted
requests can still need reconciliation. A database lock can outlive
the caller while PostgreSQL processes cancellation.

Each receipt stores the owner UUID, hashes of the key and batch, the item
count, completion time, ordered IDs and a checksum. This lets you
import identical ads in different batches and retry safely across restarts.
Checking ad contents alone would
discard intentional repeats. The checksum catches accidental damage.
A missing row, changed lookup key or privileged database rewrite can
defeat replay protection.

Back up and restore ads and receipts together. Before cleanup, pause
imports, confirm the database clock and reconcile uncertain writes.
Agree on retention and erasure with the data owner. Run the
[cleanup query](internal/cmd/ads-api/dao/postgres/expire_receipts.sql)
as a separate maintenance operation. It removes up to 500 intact,
unlocked receipts older than eight days per run. Check the affected
count and investigate incomplete or damaged records before resuming.
There is no automatic cleanup.

Alert on `invalid import receipt` at error level. Pause imports and
compare affected rows with a protected backup before repairing them.
Do not bypass a damaged receipt with a new key. The message contains
no customer data. Each router allows one log write at a time and waits
a minute after it completes before reporting again. A blocked log sink
or shutdown can hide incidents, so monitor HTTP errors separately.

### Upgrading an existing Compose database

Use this procedure **before** running `docker compose up` on an existing
sample. The Postgres image stores data in an anonymous volume. Running
`down` followed by `up` can attach a new, empty database. Rebuilding
alone never runs initialization scripts on existing data.

These steps assume the stock PostgreSQL 16 sample and exclusive access to
its Docker daemon and project. Use Python 3, recent Docker Compose v2 and
the same checkout location, project name and Docker context throughout.
Block incoming writes, including queued work. Drain all writers, disable
restarts, resolve uncertain commits and verify the database clock. Keep
the original database running. Confirm the expected ads and volume
against your own records first. Plan for an API interruption during the
upgrade, followed by 24 hours without manual posting.

```sh
set -eu
docker compose stop ads-api
docker compose exec -T ads-database psql -X -U ads -d ads \
  -c 'SELECT count(*), max(id) FROM ads'
volume=$(python3 ads/upgrade.py capture)
printf 'Original database volume %s\n' "$volume"
```

Save the volume name separately. Make and verify a backup outside that
volume. For example, use `pg_dump -Fc` and restore the dump on a separate,
empty PostgreSQL instance. Compare the rows, IDs and sequence state. If
the volume is unknown, data is missing or any check fails, keep traffic
off. Find the original volume or reconcile a verified backup offline.
Never capture a replacement ID to bypass a mismatch.

After verifying the backup, run these commands from the same shell.
The [upgrade script](upgrade.py) checks the running database, table
layout and version before recreating the container. It refuses a
downgrade and verifies the original volume and running image. Apply only
missing migrations, in order. Each runs in its own transaction. Use
`migrate` for 003 and `quota` for [004](internal/cmd/ads-api/dao/postgres/migrations/004_manual_publications.sql).
The latter requires the import receipt schema and a valid cleanup index.
If a rebuild was interrupted, keep writers stopped until the database
operator repairs the index and verifies the original data. Never apply
the fresh setup script directly to a populated volume.

```sh
set -eu
python3 ads/upgrade.py recreate "$volume"
docker compose exec -T ads-database psql -X -U ads -d ads \
  -c "SELECT to_regclass('public.import_receipts'), to_regclass('public.manual_publications')"
```

If the database predates 003 and has no receipt table, run this first.

```sh
python3 ads/upgrade.py migrate "$volume"
```

If 003 is installed and 004 is still missing, run this next. Stop if
the tables disagree with your migration history.

```sh
python3 ads/upgrade.py quota "$volume"
```

Verify the upgraded database, including any previously installed tables.

```sh
docker compose exec -T ads-database psql -X -U ads -d ads \
  -c 'SELECT count(*), max(id) FROM ads' -c '\d import_receipts' \
  -c '\d manual_publications' -c 'SELECT opens_at FROM manual_quota_start'
```

Compare rows, receipt data, sequences and indexes against your records.
Keep traffic off if any check fails. The health endpoint does not check
the schema.

### Manual publication history

Check the recorded `opens_at` before restarting. The `quota` command
sets it 24 elapsed hours ahead even on an existing volume that still
looks new. Surviving ads mix imports with manual posts and omit deleted
listings. Starting with an empty allowance history could admit five extra
posts per owner. Do not shorten the pause or reapply the migration.

After verifying all instances run the enforcing build and the database
checks pass, start the APIs with `docker compose up -d --build --wait`.
Keep outside traffic blocked until read and import replay checks pass
and you verify that a valid manual attempt during the pause returns
`503` with the remaining delay and leaves the database unchanged. Reads,
imports and deletes can then resume. Manual posting opens automatically
at the stored time. A missing migration causes manual writes to fail
with `500` even when `GET /health` succeeds.

On first startup the stock sample can open immediately. Initialization
checks for the 100 original seed IDs with historical timestamps, the
expected sequence state and no receipts. Deletes do not rewind the
sequence. A reset sequence or incomplete restore makes this evidence
unreliable. Keep writes closed and recover from a consistent backup
if the history is uncertain.

Back up ads, publication events, the opening time and import receipts
together. Deleting an ad leaves its publication record intact. Agree
on retention and erasure with the data owner. After verifying the clock
and resolving pending writes, an operator can run this from the repository
root with `DATABASE_URL` set to the intended maintenance database.

```sh
psql -X -v ON_ERROR_STOP=1 "$DATABASE_URL" -f ads/internal/cmd/ads-api/dao/postgres/expire_manual_publications.sql
```

Each run removes at most 500 unlocked publication records strictly older
than 48 elapsed hours, leaving an extra day beyond the quota window.
Check the affected count before repeating. There is no automatic cleanup.
Stop cleanup if the clock, restore point or publication data is suspect.

### Operating the limit

Test five posts, the sixth refusal and an independent import on a disposable
stack before enabling traffic. Web and mobile owners should verify draft
recovery and retry behavior. Operations should check clock synchronization,
pool sizing, lock waits, backups and the opening time after restart.
For uninterrupted posting, an alternative would require a verified day of
complete manual history across all writers, including deletions. The
sample has no such history.

Each router admits up to five manual requests to storage alongside two
import handlers. They share ten connections with reads and deletes. The
owner lock serializes concurrent decisions. A manual lock wait is capped
at three seconds or a shorter database limit. One owner can occupy all
five slots and cause `503` for others. Canceled transactions can hold
connections during rollback, so reads can still queue. The request budget
does not guarantee when commit or cleanup finishes. Verify PostgreSQL
`idle_in_transaction_session_timeout` and TCP keepalives for lost clients.

Before public access require verified identity, per-owner and global
traffic limits, upload limits, TLS, managed secrets and least privilege.
Stage the rollout on a consistent primary. Monitor response codes,
latency, pool waits, lingering sessions and lock contention without
logging request contents. Investigate unexpected `429`, `503` or `500`
rates. Stop writes and cleanup on clock uncertainty, missing events,
schema mismatch or inconsistent recovery. A clock step backward between
the quota decision and publication fails the write with `500`.

Never mix old writers with enforcing servers. Roll back only to a compatible
build. If an older build bypasses the limit, keep the entire stock ads API
offline, including reads, until you can roll forward or restore consistent
history. Stock Compose cannot block just one route.

## Deleting an ad

`DELETE /ads/{adID}` permanently removes one ad. The service takes a signed 64-bit
ID from the path and the caller from the request context. PostgreSQL matches
the ID and owner in one statement. If another writer changes the owner while a
delete waits for a row lock, the former owner cannot remove the transferred ad.

The [OpenAPI contract](internal/cmd/ads-api/specs/openapi.yaml) describes the
request. Use the sample's raw owner UUID in `Authorization`. The sample trusts
this value, and public reads expose owner IDs.

> Run examples on an isolated host. The sample publishes the API and
> PostgreSQL on loopback. Other local processes can still access both.

| Status | Meaning |
| --- | --- |
| `204` | Deleted. Subsequent detail and list reads no longer include this ad. |
| `401` | Missing or blank caller. This check runs before path parsing. |
| `400` | The ad ID is malformed or outside the signed 64-bit range. |
| `404` | No match for this caller. The ad may be absent, owned by someone else, or the supplied UUID may be invalid. |
| `500` | Unexpected storage failure. |

All responses have an empty body. A repeated delete returns `404` and leaves
the ad absent. Another caller can receive the same status while the ad is still live.

## Try it locally

Build from a clean checkout on an isolated host. The shared build rules admit
module files and non-test Go sources under `ads/`, `common/` and `users/`. Keep
local Go files out of those directories when building images.

For a fresh installation, run `docker compose up -d --build --wait` to build
the [sample stack](../README.md#launching-the-stack) and wait for its health checks.
The example requires curl and Python 3. It creates a disposable listing and uses
only the ID returned by that request. Expect `204` followed by `404`.
Each run uses one manual slot for 24 hours.

```sh
(
  set -eu
  api=http://127.0.0.1:8080
  owner=00000000-0000-0000-0000-000000000001
  created=$(curl -fsS "$api/ads" -H "Authorization: $owner" \
    -H 'Content-Type: application/json' \
    -d '{"title":"Delete example","price_cents":100,"photo_url":"https://example.com/item.jpg"}')
  id=$(printf '%s' "$created" | python3 -c 'import json, sys; print(int(json.load(sys.stdin)["id"]))')
  for attempt in 1 2; do
    curl -sS -o /dev/null -w '%{http_code}\n' -X DELETE \
      -H "Authorization: $owner" "$api/ads/$id"
  done
)
```

## Running the lookup

| Setting | Default | How it works |
| --- | --- | --- |
| `IDENTITY_URL` | `http://localhost:8081` | Compose uses `http://users-api:8081` and keeps the port internal. |
| `IDENTITY_TIMEOUT` | `250ms` | Covers the entire user request, including the response body. An earlier caller deadline wins. |

Set the timeout as a Go duration. Missing, invalid or nonpositive values
use the default. The API caps longer timeouts at `2s` to leave room for
shutdown. Use a trusted service without redirects. The client follows
redirects and reads the first JSON value without a size limit.

Each ads process has 64 seller lookup slots. If all are busy, the next
request skips the lookup immediately. The API neither caches names nor
retries failed lookups.

At startup, the ads API also sets Go's default HTTP transport to allow up
to 64 connections per host, including up to 64 idle ones. This affects all
outbound calls that use that transport. A connection attempt can outlive
the request until it succeeds or times out. A new lookup may then spend
part of its timeout waiting for a connection.

### Monitoring seller lookups

The ads API can start and serve reads during a user service outage.
Its health check still passes. Track lookup latency, the share of ads with
a null username and concurrent calls per replica before scaling.

Look for `seller username unavailable` in the logs.

| Reason | What it means |
| --- | --- |
| `lookup_failed` | The user was missing or the call failed, for example during an outage. |
| `invalid_user` | The returned ID differed from the owner ID or the nickname was blank. |
| `capacity` | All 64 lookup slots were busy. |

Reads never wait for the warning. Each router sends one at a time and waits
a minute after it finishes before logging again. A single missing seller can
mask another failure during that minute. A blocked log writer or shutdown
can also cause lost warnings.

### Shutting down

On SIGINT or SIGTERM, both APIs start their five-second shutdown window
without writing a `shutting down` message. Go reports temporary accept errors
before retrying a connection. Both servers send those reports asynchronously
so a blocked warning on stderr cannot stall retries or hold up shutdown.
Each server allows one `net/http` diagnostic in flight. It drops overlapping
messages, including reports of recovered panics, and can lose the last message
on exit. A stalled writer can hold one goroutine per server. Startup logs
and errors during shutdown or database close can still block.

When stopping the sample stack after a burst, stop the ads API first so its
connections close. An unused connection to the sample user service can take
up its entire five-second shutdown window.

### Rolling out username support

Update strict JSON decoders to accept the new nullable field before rollout.
Consumers should tolerate an absent field during a mixed deployment or rollback.
Username lookup itself requires no schema change. For a rollback, keep
the signed price filters and [import safeguards](#rolling-out-retries).

## Run the tests

From the repository root, run `go test -count=1 ./...` for the default suite.
It checks routing, caller selection, signed IDs, UUID formats, SQL arguments,
requests canceled before execution and error mapping. Database tests skip
when `ADS_TEST_DATABASE_URL` is unset. Use `-v` to see the skip reason.

`TestHeadAd` checks the bytes sent over HTTP and counts seller lookups.
`TestImportAdsBody` checks which inputs reach the import operation.
`TestHandlerImportAds` checks ID order and what happens when a write fails.
The PostgreSQL tests check atomicity, competing retries, canceled uploads,
lost commit replies, recovery after shutdown and cleanup on seeded data.
They also time list and detail reads while both import writes are blocked.

### PostgreSQL tests

For the full suite, use a disposable PostgreSQL database. These commands start
only the database from [Compose](../docker-compose.yml). The tests exercise Go
handlers directly and start local servers for HTTP checks. Race detection
requires cgo and a C compiler. Omit `-race` to run without it.

```sh
docker compose up -d --wait ads-database
export ADS_TEST_DATABASE_URL='postgres://ads:ads@localhost:5432/ads?sslmode=disable'
go test -race -shuffle=on -count=1 ./...
go vet ./...
```

To run the database tests, including [lookup](internal/cmd/ads-api/get_ad_integration_test.go) and
[write and cancellation](internal/cmd/ads-api/delete_ad_integration_test.go)
scenarios, keep the variable set and run

```sh
go test -v -count=1 -shuffle=on -run 'Postgres$' ./ads/internal/cmd/ads-api/...
```

For ten shuffled repetitions, replace `-count=1` with `-count=10`.

| Scenario | What the test verifies |
| --- | --- |
| Manual creation | [Quota tests](internal/cmd/ads-api/manual_integration_test.go) cover rolling expiry, deletion, imports, failures and reopening after a pause. Separate tests exercise [competing writers](internal/cmd/ads-api/manual_contention_test.go), [shutdown](internal/cmd/ads-api/import_shutdown_test.go) and [capacity recovery](internal/cmd/ads-api/manual_capacity_test.go). |
| Manual publication storage | The [store tests](internal/cmd/ads-api/dao/postgres/manual_integration_test.go) check upgrade timing, lock waits, clock changes, transaction rollback and bounded cleanup. |
| Lookup | IDs 1 and 4294967297 have the same low 32 bits. Each must return its own ad and seller even with a row at ID 0. A missing row and an unavailable table produce different statuses without contacting identity. |
| Rejection and retry | The stored rows remain unchanged after denied requests. Deletion removes only the requested ad. |
| Concurrent deletes | Two database sessions wait on the same row. With the same owner, only one delete succeeds. After a transfer, both former-owner requests return 404 and the new owner keeps the ad. |
| Rollback | Rejecting an invalid caller leaves the transaction usable. A delete is visible only inside the transaction. A separate session checks every field of every row before and after rollback. |
| Cancellation | PostgreSQL confirms that a read or delete is blocked. Canceling the query clears the wait before the lock is released. All rows stay unchanged. |

The database user needs permission to create schemas and temporary tables.
Each delete or cancellation test creates a schema, runs the table migration
and drops the schema from a fresh session. Allow spare connections for
cancellation and cleanup.

The lookup test starts a local user service. With a 500 ms delay, the
default timeout yields a null username and a one-second timeout returns
the name. Other tests cover cancellation, capacity and recovery without a
separately running user service.

The concurrency test uses PostgreSQL's default `READ COMMITTED` isolation
and three simultaneous connections. It checks `pg_locks` and
`pg_blocking_pids` before releasing the row. It transfers ownership through
SQL because the API has no transfer endpoint.

If you started the database only for these tests, stop it with
`docker compose stop ads-database`.

### Shutdown and logging tests

`TestShutdownDrainsActiveRequest` holds a real HTTP request open for 3.5 seconds
once the listener closes and checks that the client receives the response.
On Unix, `TestShutdownDuringUsernameWarning` sends SIGTERM to an isolated
child process while a seller warning holds the logger. Shutdown must
finish before the test releases the writer.

`TestAcceptDuringBlockedWarning` injects two temporary listener errors and checks
that a new request succeeds, shutdown completes and the first diagnostic arrives
intact after release. `TestServerErrorLog` checks buffer reuse, overlapping
writes and recovery.

## Continuous integration

The [Go and PostgreSQL job](../.github/workflows/ci.yml) runs on pull requests
and pushes to `main`.

1. Check Go 1.26.12, dependencies, formatting, `go vet`, compilation,
   OpenAPI examples and the result checker. Run `govulncheck` on the
   source with tests and verify detection in source and binary modes.
2. Export the Docker build context, compare it with the expected files
   and compile both APIs from those exact inputs.
3. Run the race suite against PostgreSQL 16 with a non-superuser role.
   Check for stray schemas and module changes even on test failure.
4. Build both [Compose targets](../Dockerfile) without cache. Inspect the
   compiler and scan the two actual executables. Verify the Trivy image
   signature and scan both Alpine runtimes for high and critical findings,
   including those without a fix. A test inventory checks that the same
   scanner and database recognize a known issue.
5. Delay fresh database initialization to verify TCP startup ordering.
   Check seller lookup, price precision, import rollback and replay.
   Rehearse the upgrade on a populated anonymous volume and verify that
   unsafe volume, schema and version changes are rejected. On fresh and
   upgraded volumes check five manual successes, a sixth refusal, import
   independence and quota persistence after restart.

The [image checks](../.github/ci/images.sh) need an isolated Linux Docker
daemon. They create and remove disposable projects and volumes.
Compose uses the shared build for both services. It does not use the
original users Dockerfile. Signed package updates and advisory data can
change between runs. Retain the exact tested images before deployment.
Database operators must assess the PostgreSQL image separately.

To run the checker tests and race suite locally, keep the disposable
database running and set `ADS_TEST_DATABASE_URL` as above. From the repository
root, use Bash and Python 3.

```bash
(cd .github/ci && python3 -B -m unittest -v) &&
  bash .github/ci/run-tests.sh
```

The [result checker](../.github/ci/check_tests.py) matches the package list
from Go and requires the critical API, database and shutdown tests to pass. It rejects skipped
tests, incomplete results and packages with test files that run no tests.
Packages without test files may skip. When adding or renaming an integration
case, update both `REQUIRED` and the independent `CONTRACTS` fixture in the
[checker tests](../.github/ci/test_check_tests.py). The [test script](../.github/ci/run-tests.sh)
sets `GOFLAGS=-mod=readonly` so local test filters cannot silently reduce
coverage. A failure from either Go or the checker fails the job. The checker
prints logs until Go finishes so other packages can complete their cleanup.
