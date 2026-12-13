# Ads API

## Looking up an ad

`GET /ads/{adID}` passes the signed 64-bit ID to a single primary-key lookup.
It returns the matching ad with a UTC timestamp, `400` for an invalid ID,
`404` for a missing row and `500` for a database failure. Only a successful
lookup of the ad triggers a request for its seller. The service uses the stored
`user_id` and sends no caller credentials.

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

Every successful detail response includes `username`. It contains the seller's
nickname verbatim. If the user is missing, the ID differs, the name is blank,
the lookup fails or all slots are busy, the ad still returns `200` with
`"username": null`. A canceled caller stops the lookup. `GET /ads` keeps its
six fields per ad and makes no user requests.

### Running the lookup

- `IDENTITY_URL` defaults to `http://localhost:8081`. Compose uses
  `http://users-api:8081` without publishing a user port. Ads can start and
  serve reads while the user service is unavailable. Configure a trusted
  service without redirects. The supplied client follows redirects and decodes
  the first JSON value without a response size limit.
- `IDENTITY_TIMEOUT` bounds the user call, including reading the body. It
  defaults to `250ms` for absent, invalid or nonpositive durations. Positive
  Go durations above `2s` are capped to leave time in the five-second shutdown
  window. An earlier caller deadline wins.
- Each ads process shares one router with 64 lookup slots. When all are busy,
  the next read skips the lookup immediately. There is no application retry
  or cache. The supplied client uses Go's default transport, so the ads
  executable sets its per-host connection and idle limits to 64 at startup.
  This affects all outbound HTTP in this process. A dial can continue after
  a request ends and occupy a slot in the connection pool until it finishes
  or hits the default dial timeout. An admitted lookup can wait for a
  connection within its own time budget.

These limits are starting assumptions. Before scaling, measure identity latency,
the fraction of null usernames and concurrent calls per replica. Look for
`seller username unavailable` warnings with reason `lookup_failed`,
`invalid_user` or `capacity`. A missing seller and an upstream outage both
produce `lookup_failed`. Each router allows one warning in flight and waits a
minute after it completes before logging again. Reads never wait for a warning.
One missing seller can mask another failure, and a blocked log sink or process
shutdown can cause warnings to be lost.
The ads health check stays green during identity outages.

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

Update strict JSON decoders to accept the new nullable field before rollout.
Consumers should tolerate an absent field during a mixed deployment or rollback.
Reverting the ads binary and Compose configuration requires no database migration.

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

## Run the tests

From the repository root, run `go test -count=1 ./...` for the default suite.
It checks routing, caller selection, signed IDs, UUID formats, SQL arguments,
requests canceled before execution and error mapping. Database tests skip
when `ADS_TEST_DATABASE_URL` is unset. Use `-v` to see the skip reason.

For the full suite, use a disposable PostgreSQL database. These commands start
only the database from [Compose](../docker-compose.yml). The tests run the Go
handlers directly. The race detector requires cgo and a C compiler. Omit
`-race` to run the same scenarios without race detection.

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

Each delete and cancellation test needs permission to create a schema. The test runs the table
migration there and drops the schema in a fresh session during cleanup.
The lookup test also needs temporary table privileges. It starts a local user
server and exercises the startup configuration. A 500ms reply yields null
with the default timeout and a name with a one-second override. The Go tests
also exercise cancellation, capacity, recovery and timeout boundaries without
requiring a separately running user service. Allow spare connections
for PostgreSQL cancellation and cleanup.

`TestShutdownDrainsActiveRequest` holds a real HTTP request open for 3.5 seconds
once the listener closes and checks that the client receives the response.
On Unix, `TestShutdownDuringUsernameWarning` sends SIGTERM to an isolated
child process while a seller warning holds the logger. The child must
complete graceful shutdown before the test releases the writer.
`TestAcceptDuringBlockedWarning` injects two temporary listener errors and checks
that a new request succeeds, shutdown completes and the first diagnostic arrives
intact after release. `TestServerErrorLog` checks buffer reuse, overlapping
writes and recovery.

The concurrency test assumes PostgreSQL's default
`READ COMMITTED` isolation and needs three simultaneous connections. It
checks `pg_locks` and `pg_blocking_pids` before releasing the row. The test
simulates a transfer with SQL. The API has no transfer endpoint.

If you started the database only for these tests, stop it with
`docker compose stop ads-database`.

## Continuous integration

The [Go and PostgreSQL job](../.github/workflows/ci.yml) runs on pull requests
and pushes to `main`. It checks modules and formatting, runs `go vet`, builds
without cgo and tests the result checker. A scratch Docker build checks that
only the module files and non-test Go sources reach the image, even when
local notes and environment files are present. CI compiles both services
from those files. The job runs the Go race suite
against a disposable PostgreSQL 16 service. The test role can create schemas
and temporary tables. The job verifies that the role has no superuser
privileges, no delete fixtures remain and `go.mod` and `go.sum` are unchanged.

To reproduce the test gate from the repository root, keep the disposable
database running and set `ADS_TEST_DATABASE_URL` as above. Use Bash and Python 3.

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
