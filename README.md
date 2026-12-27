# Leboncoin backend assessment

The Ads API stores listings in PostgreSQL and gets seller names from the supplied user service. The [original brief](INSTRUCTIONS.md) describes a read-heavy service with occasional writes.

| Task | Decision | How to verify |
| --- | --- | --- |
| 1. Find an ad | Pass the requested ID to the primary-key lookup. | [Fetch two different ads and a missing ID](ads/internal/cmd/ads-api/get_ad_integration_test.go) |
| 2. Delete an ad | Match the ad and owner in one SQL statement. | [Race deletion against an ownership change](ads/internal/cmd/ads-api/delete_ad_integration_test.go) |
| 3. Show the seller | Use the supplied client on detail GET. Return `username: null` if the lookup fails. | [Check seller failures, concurrent reads and HEAD](ads/internal/cmd/ads-api/username_test.go) |
| 4. Rename the price | Keep integer cents. Offer exact decimal prices through a versioned contract if clients need euros. | [Price proposal and test plan](ads/price-contract.md) |
| 5. Retry an import | Commit one batch and its optional retry receipt together. | [Recovery proposal](ads/import-retries.md) and [lost response test](ads/internal/cmd/ads-api/import_deadline_test.go) |
| 6. Limit manual posts | Count five publications per owner in a rolling day, even after deletion. Imports stay independent. | [Competing writers and exact expiry](ads/internal/cmd/ads-api/manual_contention_test.go) |

## Try it locally

Start a fresh stack with Docker Compose v2. For an existing database, [check the upgrade steps first](ads/operations.md#upgrade-an-existing-volume).

```sh
docker compose up -d --build --wait
curl -fsS http://127.0.0.1:8080/ads/1
```

Ad 1 is a leather sofa sold by `bob`. Ads and PostgreSQL bind to loopback on ports 8080 and 5432. Override them with `ADS_PORT` and `ADS_DB_PORT`. The user service stays on the Compose network.

Use HTTP/1.1 or later for writes, including the connection from any proxy to the API.

See the [usage guide](ads/README.md) for writes, filters and retries, or open the [OpenAPI contract](ads/internal/cmd/ads-api/specs/openapi.yaml). Use `docker compose stop` to keep the sample containers and data for later.

**Authentication proposal.** The sample starts read-only. Writes require a verified bearer token. Manual creation and deletion use `ads:write`, while imports and their retries use `ads:import`. [Configure the issuer](ads/README.md#enabling-writes) for interactive writes or run the tests below with their temporary HTTPS issuer. No external account is needed to run the tests.

## Run the tests

From the repository root, use Go 1.26 with a C compiler for race detection. The following runs the full suite against the disposable Compose database. Adjust the URL if you changed the database port.

```sh
docker compose up -d --wait ads-database
export ADS_TEST_DATABASE_URL='postgres://ads:ads@127.0.0.1:5432/ads?sslmode=disable'
go test -race -shuffle=on -count=1 ./...
go vet ./...
```

The database tests create and drop isolated schemas. Without the variable they skip, so use `go test -count=1 ./...` for a quick local check. CI requires PostgreSQL and fails on skipped tests. It also [checks for missing results](.github/ci/run-tests.sh) for authorization, ownership, quota, import recovery, prices, filtering and upload handling.

## Submission history

The template asks for a fresh copy in the first commit and assessment work from the second. This repository retains the upstream history. [`cae4aa4`](https://github.com/mo-dhia/backend-hiring-assessment/commit/cae4aa4) is the last template snapshot. Run `git diff cae4aa4 HEAD` to review the complete submission.
