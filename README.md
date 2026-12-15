# Way of working

This repository is read-only, click on "Use this template" => "Create a new repository" and work on your copy just as you would on a live one. \
Please make sure the first commit on your repo is the fresh copy of the original repository, please start your work from the second commit only. \
Once you are satisfied with your work, please send your public repository url to the hiring manager.

# Hiring instructions

Please refer to [these instructions](INSTRUCTIONS.md).

# Ads API

Use the Ads API to browse, publish and delete classified ads. The
[service guide](ads/README.md) covers seller lookups, bulk imports and
deletion. The [OpenAPI reference](ads/internal/cmd/ads-api/specs/openapi.yaml)
lists the request and response formats.

## Requirements

- Docker with the Compose plugin to run the sample stack
- Go 1.26.12 to reproduce the compiler used in CI and the API images

## Launching the stack

**Already running the sample?** Follow the [database upgrade steps](ads/README.md#upgrading-an-existing-compose-database)
before starting a new build. Existing databases need migration 003 for
safe import retries and 004 for manual posts. The upgrade pauses manual
creation for 24 hours. Reads, deletes and imports can resume once the
upgrade checks pass. Taking the stack down can detach your data volume.

For a fresh start, use a clean checkout on an isolated host. The sample
trusts caller-supplied user IDs and uses local database credentials.

```bash
docker compose up -d --build --wait
```

Open `http://127.0.0.1:8080/ads` to see the sample ads. The API waits
for PostgreSQL to accept TCP connections. Both ports bind to loopback.
Set `ADS_PORT` or `ADS_DB_PORT` to override 8080 or 5432. The user service
stays on the internal network.

Compose builds both APIs from the [shared Dockerfile](Dockerfile).
The build can see module files and non-test Go sources in `ads/`,
`common/` and `users/`, including untracked Go files. The final containers
run as a non-root user and contain the compiled service and Alpine runtime.

## Model

An ad has a title, a price in euro cents, a photo URL and an owner. The ads
API stores the owner's ID and looks up their nickname when you request a
single ad. Listing ads skips that lookup.
See [the price proposal](ads/price-contract.md) for how to display euros
without losing cents or breaking existing apps.

## API

| Method | Path | Owner ID required | What it does |
| --- | --- | --- | --- |
| `GET` | `/health` | No | Check that the API responds |
| `GET` | `/ads` | No | List ads and [filter by price](ads/README.md#filtering-by-price), `title`, or `user_id` |
| `GET` | `/ads/{adID}` | No | [Read an ad and its seller's username](ads/README.md#looking-up-an-ad) |
| `HEAD` | `/ads/{adID}` | No | [Check an ad without downloading its body](ads/README.md#checking-an-ad-with-head) |
| `POST` | `/ads` | Yes | [Publish up to five ads per owner in a rolling 24-hour window](ads/README.md#creating-an-ad) |
| `POST` | `/ads/import` | Yes | [Import up to 500 ads and retry with Idempotency-Key](ads/README.md#importing-ads) |
| `DELETE` | `/ads/{adID}` | Yes | [Delete an ad you own](ads/README.md#deleting-an-ad) |

Each `GET` route also accepts `HEAD`. The server sends the headers without the response body.

If an import stops halfway or its reply is lost, see [how to resume a batch
without duplicating ads](ads/import-retries.md).

```bash
# Health check
curl -s -v http://127.0.0.1:8080/health

# List ads (with optional filters)
curl -s 'http://127.0.0.1:8080/ads?title=bike&min_price_cents=1000'

# Get a single ad
curl -s http://127.0.0.1:8080/ads/1

# Create an ad (requires Authorization header)
curl -i -sS -X POST http://127.0.0.1:8080/ads \
  -H 'Authorization: 00000000-0000-0000-0000-000000000001' \
  -H 'Content-Type: application/json' \
  -d '{"title":"Mountain bike","price_cents":12000,"photo_url":"https://example.com/photos/bike.jpg"}'
```

A successful manual post returns `201` and the new ID. Each post counts
for 24 hours, even after deletion. Imports do not count toward this limit.
For `429` (quota reached) or `503` (temporarily unavailable), keep the
draft and wait at least the seconds in `Retry-After`. After a lost reply
or `500`, check whether the ad was published before trying again.

## Authentication

For writes, put the owner's UUID directly in the `Authorization` header.
The sample accepts this value without verifying who sent it. Anyone who
can reach the API can copy an owner ID from a public ad and use it to
write as that owner.

```
Authorization: 00000000-0000-0000-0000-000000000001
```

## Tests

Run the default Go suite from the repository root.

```shell
go test -count=1 ./...
```

PostgreSQL tests skip unless `ADS_TEST_DATABASE_URL` is set. See the
[database test instructions](ads/README.md#run-the-tests) for the full suite.
