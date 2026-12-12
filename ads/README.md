# Deleting an ad

`DELETE /ads/{adID}` permanently removes one ad. The service takes a signed 64-bit
ID from the path and the caller from the request context. PostgreSQL matches
the ID and owner in one statement. If ownership changes while a delete waits
for a row lock, the former owner's request cannot remove the transferred ad.

The [OpenAPI contract](internal/cmd/ads-api/specs/openapi.yaml) describes the
request. Use the sample's raw owner UUID in `Authorization`. The sample trusts
this value. Keep the demo local because public reads expose owner IDs.

| Status | Meaning |
| --- | --- |
| `204` | Deleted. Subsequent detail and list reads no longer include this ad. |
| `401` | Missing or blank caller. This check runs before path parsing. |
| `400` | The ad ID is malformed or outside the signed 64-bit range. |
| `404` | No match for this caller. The ad may be absent, owned by someone else, or the supplied UUID may be invalid. |
| `500` | Unexpected storage failure. |

All responses have an empty body. A repeated delete returns `404` and leaves
the ad absent. A `404` alone cannot prove that another owner lost their ad.

## Try it locally

Start the [sample stack](../README.md#launching-the-stack) and run this example
from a shell with curl and Python 3. It creates a disposable listing and uses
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
