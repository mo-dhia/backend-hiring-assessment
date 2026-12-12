# Ads API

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

To repeat the [delete scenarios](internal/cmd/ads-api/delete_ad_integration_test.go)
with the variable still set, run

```sh
go test -v -count=10 -run 'Delete.*Postgres' ./ads/internal/cmd/ads-api
```

| Scenario | What the test verifies |
| --- | --- |
| Rejection and retry | The stored rows remain unchanged after denied requests. Deletion removes only the requested ad. |
| Concurrent deletes | Two database sessions wait on the same row. With the same owner, only one delete succeeds. After a transfer, both former-owner requests return 404 and the new owner keeps the ad. |
| Rollback | Rejecting an invalid caller leaves the transaction usable. A subsequent delete is visible inside that transaction and rollback restores the row. |

Each delete test needs permission to create a schema. The test runs the table
migration there and drops the schema in a fresh session during cleanup.
The full suite also needs temporary table privileges for the GET tests.

The concurrency test assumes PostgreSQL's default
`READ COMMITTED` isolation and needs three simultaneous connections. It
checks `pg_locks` and `pg_blocking_pids` before releasing the row. The test
simulates a transfer with SQL. The API has no transfer endpoint.

If you started the database only for these tests, stop it with
`docker compose stop ads-database`.
