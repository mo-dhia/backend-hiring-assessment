# Ads API

## Looking up an ad

`GET /ads/{adID}` passes the signed 64-bit ID to a single primary-key lookup.
It returns the matching ad with a UTC timestamp, `400` for an invalid ID,
`404` for a missing row and `500` for a database failure.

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

Build from a clean checkout on an isolated host. The sample Dockerfile copies
the build context into the image, including any local files in that context.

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
| Lookup | IDs 1 and 4294967297 have the same low 32 bits. Each must return its own six fields even with a row at ID 0. A missing row and an unavailable table produce different statuses. |
| Rejection and retry | The stored rows remain unchanged after denied requests. Deletion removes only the requested ad. |
| Concurrent deletes | Two database sessions wait on the same row. With the same owner, only one delete succeeds. After a transfer, both former-owner requests return 404 and the new owner keeps the ad. |
| Rollback | Rejecting an invalid caller leaves the transaction usable. A delete is visible only inside the transaction. A separate session checks every field of every row before and after rollback. |
| Cancellation | PostgreSQL confirms that a read or delete is blocked. Canceling the query clears the wait before the lock is released. All rows stay unchanged. |

Each delete and cancellation test needs permission to create a schema. The test runs the table
migration there and drops the schema in a fresh session during cleanup.
The lookup test also needs temporary table privileges. Allow spare connections
for PostgreSQL cancellation and cleanup.

The concurrency test assumes PostgreSQL's default
`READ COMMITTED` isolation and needs three simultaneous connections. It
checks `pg_locks` and `pg_blocking_pids` before releasing the row. The test
simulates a transfer with SQL. The API has no transfer endpoint.

If you started the database only for these tests, stop it with
`docker compose stop ads-database`.

## Continuous integration

The [Go and PostgreSQL job](../.github/workflows/ci.yml) runs on pull requests
and pushes to `main`. It checks modules and formatting, runs `go vet`, builds
without cgo and tests the result checker. It then runs the Go race suite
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
