# Ads API

[Look up an ad](#looking-up-an-ad) · [Import ads](#importing-ads) ·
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

Send one JSON object to `POST /ads` with the owner's UUID in `Authorization`.
Include `title`, `price_cents` and `photo_url`. An empty string or zero is
valid. Omitting a field or sending `null` now returns `400`. See the
[creation example](../README.md#api). Each successful request creates a
new ad, even if you send an `Idempotency-Key`.

Both POST routes now accept one JSON document up to 1 MiB, including
whitespace. The API rejects extra JSON values and NUL characters in text
with `400`. Uploads that stall past 10 seconds get `408`. A body over the
limit gets `413`. Neither error writes an ad.

## Importing ads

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

Each process accepts eight simultaneous import uploads and reserves at
most two of its ten database connections for imports. Extra requests get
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
at first startup. Use this version only with a fresh, disposable database.
If you have an existing volume, keep it attached and wait for the guarded
upgrade command. Keep keyed imports off until the database and every
server have been upgraded. Without 003, keyed requests fail with `500`.
Unkeyed imports still work. Old servers ignore the header and can
create duplicates.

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

## Deleting an ad

`DELETE /ads/{adID}` permanently removes one ad. The service takes a signed 64-bit
ID from the path and the caller from the request context. PostgreSQL matches
the ID and owner in one statement. If another writer changes the owner while a
delete waits for a row lock, the former owner cannot remove the transferred ad.

The [OpenAPI contract](internal/cmd/ads-api/specs/openapi.yaml) describes the
request. Use the sample's raw owner UUID in `Authorization`. The sample trusts
this value, and public reads expose owner IDs.

> **Run the examples on an isolated host.** Compose publishes API port 8080
> and database port 5432 without specifying a host address. The loopback URL
> in the example only controls where curl connects. See [Docker port publishing](https://docs.docker.com/engine/network/port-publishing/#setting-the-default-bind-address-for-containers).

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

From the repository root, run `docker compose up -d --build --wait` to build
the [sample stack](../README.md#launching-the-stack) and wait for its health checks.
The example requires curl and Python 3. It creates a disposable listing and uses
only the ID returned by that request. Expect `204` followed by `404`.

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
Reverting the ads binary and Compose configuration requires no database migration.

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

To repeat the [lookup](internal/cmd/ads-api/get_ad_integration_test.go) and
[write and cancellation](internal/cmd/ads-api/delete_ad_integration_test.go)
scenarios with the variable still set, run

```sh
go test -v -count=10 -shuffle=on -run 'Postgres$' ./ads/internal/cmd/ads-api
```

| Scenario | What the test verifies |
| --- | --- |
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

1. Check modules and formatting, run `go vet`, build without cgo and test the
   result checker.
2. Export the shared Docker build context and compare the files with the
   expected module files and non-test Go sources. Compile both services from
   the exported files. This checks the file filter without starting containers
   for the two APIs.
3. Run the race suite against a disposable PostgreSQL 16 database. Confirm
   the test role can create schemas and temporary tables without superuser
   privileges, no delete or cancellation schemas remain and the module files are unchanged.

To run the checker tests and race suite locally, keep the disposable
database running and set `ADS_TEST_DATABASE_URL` as above. From the repository
root, use Bash and Python 3.

```bash
(cd .github/ci && python3 -B -m unittest -v) &&
  bash .github/ci/run-tests.sh
```

The [result checker](../.github/ci/check_tests.py) matches the package list
from Go and requires each database scenario above to pass. It rejects skipped
tests, incomplete results and packages with test files that run no tests.
Packages without test files may skip. When adding or renaming an integration
case, update both `REQUIRED` and the independent `CASES` fixture in the
[checker tests](../.github/ci/test_check_tests.py). The [test script](../.github/ci/run-tests.sh)
sets `GOFLAGS=-mod=readonly` so local test filters cannot silently reduce
coverage. A failure from either Go or the checker fails the job. The checker
prints logs until Go finishes so other packages can complete their cleanup.
