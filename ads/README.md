# Using the Ads API

[Start the sample](../README.md#try-it-locally), then run these examples in the same shell. The [OpenAPI reference](internal/cmd/ads-api/specs/openapi.yaml) lists the fields and responses.

```sh
api=http://127.0.0.1:8080
owner=00000000-0000-0000-0000-000000000002
curl -fsS "$api/ads/1"
curl -sSI "$api/ads/1"
curl -fsS "$api/ads?title=sofa&min_price_cents=1000&user_id=$owner"
```

## Read an ad

`GET /ads/{adID}` includes the seller's current nickname. A missing seller, a mismatched ID, a blank name, a slow response or a busy user service leaves the ad available with `"username": null`. Clients should hide the name in that case. `HEAD` checks existence without a seller lookup, body or calculated content length.

A malformed signed 64-bit ID gives `400`, a missing ad `404` and a database failure `500`. `GET /health` checks that the API responds.

## Filter the list

`GET /ads` returns `{"ads":[...]}` without seller names. It returns all matches, with no guaranteed order. Keep broad queries to small datasets.

- Omit `user_id` or leave it empty to include all owners. UUID case, braces and optional group separators are equivalent. A nonempty invalid UUID matches nothing.
- `title` uses a case-insensitive PostgreSQL pattern. `%` matches any string and `_` one character. Encode a percent sign as `%25` and a semicolon as `%3B`. Use UTF-8, for example `/ads?title=v%C3%A9lo` for vélo.
- `min_price_cents` and `max_price_cents` are inclusive signed 64-bit integers. An omitted, empty or zero bound is inactive. Reversed active bounds match nothing. Malformed or overflowing numbers give `400`. See the [price decision](price-contract.md).

GET and HEAD use the first value of each filter and ignore unfamiliar names. Since 1.7.1, the list handler returns an empty `400` for bad percent escapes, raw semicolons or too many parameters, even if only a tracking parameter is malformed. Earlier versions could silently drop filters. The handler also rejects a NUL or invalid UTF-8 in the selected title with `400`.

If a GET or HEAD includes `access_token`, the API checks the original query syntax before routing to the list or redirecting to it. For example, `/ads?title=bike;access_token=x` gives an empty `400`. Removing that entire field would lose the title filter. With valid syntax, the API strips the credential and the list handler checks the remaining filters.

An oversized request can hit a proxy or HTTP server limit before it reaches the list handler. For example, the bundled server can return `431` for a very long request line.

## Write requests

Use HTTP/1.1 or later throughout the request path. The bundled listener serves HTTP/1.1. The application closes HTTP/1.0 reads after one response and rejects HTTP/1.0 POST and DELETE with an empty `400` before routing, even on unknown paths. A proxy or the HTTP parser can reject malformed framing earlier with its own error body.

## Enabling writes

You can browse immediately. The default stack starts with writes disabled.
To exercise the full write flow locally without an account, run the
[PostgreSQL tests](../README.md#run-the-tests). They start a temporary HTTPS issuer.
The sample user service only supplies seller names.

For interactive use, configure the Ads service with all four settings
through a secret manager and recreate the service. Compose forwards them
from the environment. Restrict access to Compose configuration, process
environments and container inspection. They can reveal the client secret.
Never share their output with live credentials.

| Variable | Value |
| --- | --- |
| `ADS_AUTH_ISSUER` | Exact HTTPS issuer identifier for this environment |
| `ADS_AUTH_INTROSPECTION_URL` | Fixed HTTPS endpoint for checking tokens |
| `ADS_AUTH_CLIENT_ID` | Service account allowed to check Ads access tokens |
| `ADS_AUTH_CLIENT_SECRET` | Matching confidential client secret |

Use lowercase `https://` URLs without embedded credentials, queries or
fragments. Use conventional DNS names or full IP addresses. Avoid numeric
shorthand. Empty settings produce a startup warning and read-only mode.
Partial or invalid configuration stops startup. The API checks the issuer
on demand. A green `/health` confirms liveness only.

### Sending a write

Set `api` to the protected HTTPS base URL without a trailing slash.
Supply `WRITE_TOKEN` or `IMPORT_TOKEN` privately to the example shell.
Keep tracing off. Use only synthetic tokens on isolated loopback HTTP.
Send a single `Authorization: Bearer <token>` header. Allow 1 to 4096
bytes of bearer token text. The token subject sets the owner. Public
owner IDs, cookies and identity headers cannot select another owner.

- `ads:write` permits manual posts and deleting your own ads.
- `ads:import` permits batch imports, including empty batches and replays.
  Grant it only to approved importers. Imports have a separate quota policy.

Each write needs its own verification before upload processing or receipt
lookup. Reads never contact the issuer. Keep credentials out of URLs.
After the HTTP version check, the API refuses `access_token` on non-read
requests before routing. GET and HEAD strip the credential field before
any redirect. The [list query rules](#filter-the-list) still apply to the
original URL. Proxies may already have recorded it.

| Response | Next action |
| --- | --- |
| `400` with `invalid_request` | Remove query credentials, repeated headers, combined credentials or malformed bearer text. |
| `401` | Supply a bearer token instead of an owner ID or another scheme. For `invalid_token`, check the account, issuer, audience, expiry and revocation. |
| `403` with `insufficient_scope` | Request the exact permission named in the challenge. |
| `503` with `Retry-After: 1` | Verification may be disabled, busy or unavailable. Stop on disabled mode. For a temporary failure, wait at least one second and limit retries with backoff. |

These authentication refusals have empty bodies and `Cache-Control: no-store`.
The first three include `WWW-Authenticate` with `Bearer realm="ads-api"`.
Header syntax is checked even in read-only mode. A well-formed credential
then gets `503`. Other `400` responses can come from routing or body checks,
and any write can return `503` after authorization.

See [issuer requirements and rollout](operations.md#issuer-requirements) before enabling writes.

## Publish an ad

Both POST routes expect one JSON document up to 1 MiB including whitespace. Upload and storage share ten seconds after verification. Use each field once. Prices are whole euro cents, so `1900` means €19.00.

```sh
curl --http1.1 -si "$api/ads" -H "Authorization: Bearer $WRITE_TOKEN" -H 'Content-Type: application/json' \
  -d '{"title":"Desk","price_cents":1900,"photo_url":""}'
```

`201` returns the generated `id`. Manual creation requires all three fields. Free ads need a nonblank title or photo. Each committed manual post uses one of five slots for 24 hours from the database event recorded just before commit. Deletion leaves the event in place. An import never uses a slot.

On `429` keep the draft and wait the seconds in `Retry-After`. A second in-flight post for the same owner on one server can receive `503` before the quota check. A manual post has no retry key. After a lost response or `500`, check whether the listing was published before sending it again.

## Import ads

Use one fresh key per batch of up to 500 ads. Run the same command twice to get the same IDs on a fresh stack.

```sh
curl --http1.1 -si "$api/ads/import" -H "Authorization: Bearer $IMPORT_TOKEN" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: catalog-42.batch-1' \
  -d '{"ads":[{"title":"Bike","price_cents":4500},{"title":"Free chair"}]}'
```

`201` returns `ids` in input order. A key is optional, case-sensitive and 1 to 128 ASCII letters, digits, dots, underscores or hyphens. Keep the same owner, key and ordered values for retries within seven days. A changed batch under that key gets `409`. [Recover a lost reply](import-retries.md) before splitting, correcting or rekeying uncertain work.

Missing or null import fields default to empty strings and zero. A new batch containing `null`, `{}` or any item with two blank strings and zero price fails as a whole. Matching older receipts still replay. An empty batch (`{}`, `null`, or a null or empty `ads` array) returns `{"ids":[]}` and reserves a supplied key. Even empty batches require a valid owner.

## Delete an ad

Set `id` to the ID returned by your manual post. Send no body or transfer coding. Omit `Content-Length` or send a single `0`. An incomplete upload gives `400` if a response is still possible. Two requests per process may check for end of stream and delete at once. Both steps share two seconds, subject to any earlier caller deadline.

```sh
curl --http1.1 -si -X DELETE "$api/ads/$id" -H "Authorization: Bearer $WRITE_TOKEN"
```

The owner receives `204`. An absent ad or different owner gives `404`. Repeating a successful delete also gives `404`. A storage failure or two-second timeout gives `500` and the outcome can be uncertain. Check the ad before deciding what to do next.

## Other write responses

| Status | What to do |
| --- | --- |
| `400` | Check the ID, body framing, key and JSON. Remove unknown fields, embedded NULs and trailing data. |
| `408` | The upload timed out. Check your connection. |
| `413` | Reduce the upload size or item count. A complete 501st value takes precedence over later syntax errors. |
| `503` | Wait for `Retry-After`. Capacity or lock contention usually means one second. A scheduled quota start can take longer. |

An overloaded import can be refused before its body is read. On HTTP/1 the server can also send a redirect (`307`), `404` or `405` before an upload finishes. It closes the connection after replying if it leaves a body unread. Check the path and method before resending.

For service settings, upgrades and recovery, see [operations](operations.md).
