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

An oversized request can hit a proxy or HTTP server limit before it reaches the list handler. For example, the bundled server can return `431` for a very long request line.

## Write requests

Use HTTP/1.1 or later throughout the request path. The bundled listener serves HTTP/1.1. The application closes HTTP/1.0 reads after one response and rejects HTTP/1.0 POST and DELETE with an empty `400` before routing, even on unknown paths. A proxy or the HTTP parser can reject malformed framing earlier with its own error body.

## Publish an ad

Supply the owner's UUID in `Authorization` on every write. This sample trusts the caller. Both POST routes expect one JSON document up to 1 MiB including whitespace. Upload and storage share ten seconds. Use each field once. Prices are whole euro cents, so `1900` means €19.00.

```sh
curl -si "$api/ads" -H "Authorization: $owner" -H 'Content-Type: application/json' \
  -d '{"title":"Desk","price_cents":1900,"photo_url":""}'
```

`201` returns the generated `id`. Manual creation requires all three fields. Free ads need a nonblank title or photo. Each committed manual post uses one of five slots for 24 hours from the database event recorded just before commit. Deletion leaves the event in place. An import never uses a slot.

On `429` keep the draft and wait the seconds in `Retry-After`. A second in-flight post for the same owner on one server can receive `503` before the quota check. A manual post has no retry key. After a lost response or `500`, check whether the listing was published before sending it again.

## Import ads

Use one fresh key per batch of up to 500 ads. Run the same command twice to get the same IDs on a fresh stack.

```sh
curl -si "$api/ads/import" -H "Authorization: $owner" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: catalog-42.batch-1' \
  -d '{"ads":[{"title":"Bike","price_cents":4500},{"title":"Free chair"}]}'
```

`201` returns `ids` in input order. A key is optional, case-sensitive and 1 to 128 ASCII letters, digits, dots, underscores or hyphens. Keep the same owner, key and ordered values for retries within seven days. A changed batch under that key gets `409`. [Recover a lost reply](import-retries.md) before splitting, correcting or rekeying uncertain work.

Missing or null import fields default to empty strings and zero. A new batch containing `null`, `{}` or any item with two blank strings and zero price fails as a whole. Matching older receipts still replay. An empty batch (`{}`, `null`, or a null or empty `ads` array) returns `{"ids":[]}` and reserves a supplied key. Even empty batches require a valid owner.

## Delete an ad

Set `id` to the ID returned by your manual post. Send no body or transfer coding. Omit `Content-Length` or send a single `0`. An incomplete upload gives `400` if a response is still possible. Two requests per process may check for end of stream and delete at once. Both steps share two seconds, subject to any earlier caller deadline.

```sh
curl -si -X DELETE "$api/ads/$id" -H "Authorization: $owner"
```

The owner receives `204`. An absent ad, different owner or invalid owner UUID gives `404`. Repeating a successful delete also gives `404`. A storage failure or two-second timeout gives `500` and the outcome can be uncertain. Check the ad before deciding what to do next.

## Other write responses

| Status | What to do |
| --- | --- |
| `400` | Check the ID, POST owner, key and JSON. Remove unknown fields, embedded NULs and trailing data. |
| `401` | Supply a nonblank owner header. |
| `408` | The upload timed out. Check your connection. |
| `413` | Reduce the upload size or item count. A complete 501st value takes precedence over later syntax errors. |
| `503` | Wait for `Retry-After`. Capacity or lock contention usually means one second. A scheduled quota start can take longer. |

An overloaded import can be refused before its body is read. On HTTP/1 the server can also send a redirect (`307`), `404` or `405` before an upload finishes. It closes the connection after replying if it leaves a body unread. Check the path and method before resending.

For service settings, upgrades and recovery, see [operations](operations.md).
