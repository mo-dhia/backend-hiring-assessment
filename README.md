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
- Go 1.26 or later to build or test the API locally

## Launching the stack

**Use a fresh, disposable database only.** If you already have sample
data, leave the stack in place. Wait for the guarded upgrade command
before changing the running services or the database.

Use a clean checkout on an isolated host. The sample trusts caller-supplied
user IDs and publishes ports 8080 (API) and 5432 (PostgreSQL) on the host.

```bash
docker compose up -d --build --wait
```

The API listens at `http://localhost:8080`. Compose also starts PostgreSQL
and an internal user service. A fresh database loads the schema and sample ads.

Both images include the module files and non-test Go sources under `ads/`,
`common/` and `users/`. Local Go files in those directories can enter the
images even if Git ignores them.

## Model

An ad has a title, a price in euro cents, a photo URL and an owner. The ads
API stores the owner's ID and looks up their nickname when you request a
single ad. Listing ads skips that lookup.

## API

| Method | Path | Owner ID required | What it does |
| --- | --- | --- | --- |
| `GET` | `/health` | No | Check that the API responds |
| `GET` | `/ads` | No | List ads and [filter by price](ads/README.md#filtering-by-price), `title`, or `user_id` |
| `GET` | `/ads/{adID}` | No | [Read an ad and its seller's username](ads/README.md#looking-up-an-ad) |
| `HEAD` | `/ads/{adID}` | No | [Check an ad without downloading its body](ads/README.md#checking-an-ad-with-head) |
| `POST` | `/ads` | Yes | Create an ad |
| `POST` | `/ads/import` | Yes | [Import up to 500 ads and retry with Idempotency-Key](ads/README.md#importing-ads) |
| `DELETE` | `/ads/{adID}` | Yes | [Delete an ad you own](ads/README.md#deleting-an-ad) |

Each `GET` route also accepts `HEAD`. The server sends the headers without the response body.

```bash
# Health check
curl -s -v http://localhost:8080/health

# List ads (with optional filters)
curl -s 'http://localhost:8080/ads?title=bike&min_price_cents=1000'

# Get a single ad
curl -s http://localhost:8080/ads/1

# Create an ad (requires Authorization header)
curl -s -X POST http://localhost:8080/ads \
  -H 'Authorization: 00000000-0000-0000-0000-000000000001' \
  -H 'Content-Type: application/json' \
  -d '{"title":"Mountain bike","price_cents":12000,"photo_url":"https://example.com/photos/bike.jpg"}'
```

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
