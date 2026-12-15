# Should the API return a floating-point price?

**Keep `price_cents` on the current routes.** If the goal is to show
€123.45, the web and mobile apps can format `12345` cents today. I would
first show Product the same ad on each client and ask which problem
remains. A clearer label, a more convenient SDK and a new wire format have
different costs.

If integrations need a field called `price` in euros, I would offer an
opt-in API version with an **exact decimal string**. Keep one signed
64-bit cent value in Go and PostgreSQL. This is a proposal. The
[current API](internal/cmd/ads-api/specs/openapi.yaml) still accepts cents.

## Why a float can change the price

Try this in a JavaScript console.

```js
JSON.parse("70368744177664.01") === JSON.parse("70368744177664.02") // true
JSON.parse("9007199254740993") === JSON.parse("9007199254740992")   // true
```

The first two amounts differ by one cent. Both cent amounts fit in
JavaScript's safe integer range. The second pair shows a limit of today's
API too. Web clients supporting the full range must preserve the original
integer token with a lossless JSON parser before formatting. Split cents
into whole euros and a two-digit remainder using integer arithmetic.
Converting an already rounded value cannot recover the missing cent.

I would agree with Product on currency (currently EUR), major units,
allowed range, free and negative prices, and how to handle extra precision.
Check existing data and the oldest supported clients with the mobile and
web teams. A rename alone breaks existing readers. Adding a second field
to every response risks breaking strict decoders and increases traffic on
the busiest route. Two writable amounts also create a conflict rule.

A JSON number written with decimal arithmetic still lets clients parse it
as binary floating point. If a numeric type is mandatory, keep the current
API until the team agrees on a narrower range, accounts for every existing
value outside it and verifies exact cent round trips on every supported
parser, including generated SDKs. A binary32 client can lose cents much
earlier than binary64. Reject out-of-range or sub-cent input. Never round
an existing listing to make it fit.

## If a new contract is needed

The same ad would have these representations.

| Operation | Current routes | Proposed `/v2` routes |
| --- | --- | --- |
| Create body or item in an import | `{"title":"Desk","price_cents":12345,"photo_url":""}` | `{"title":"Desk","price":"123.45","photo_url":""}` |
| Price in a detail or list item | `"price_cents":12345` | `"price":"123.45"` |
| Find ads from €100 through €150 | `GET /ads?min_price_cents=10000&max_price_cents=15000` | `GET /v2/ads?min_price=100.00&max_price=150.00` |

- On `POST /ads` and `POST /ads/import`, today's decoder accepts case
  variants of known names but rejects an unknown `price` field with `400`,
  even alongside `price_cents`. A manual price is required. An omitted or
  null import price defaults to zero on a fresh item. Existing clients
  should send each field once. Keep both write responses ID-only.
- In v2 require one `price` per ad, including imported ads. Use ASCII
  `-?(0|[1-9][0-9]*)[.][0-9]{2}` matched against the entire string.
  Reject negative zero, nulls, missing amounts, duplicate or unknown
  fields, old names and mixed names with `400` before writing anything.
  Parse the signed digits directly into checked cents. Accept
  `-92233720368547758.08` through `92233720368547758.07`. Avoid taking the
  absolute value of the minimum signed integer when formatting it.
- Keep bounds inclusive. In v1 an omitted, empty or zero bound disables
  that side. Never send v2 filters to v1. It ignores unfamiliar names
  and can silently return ads outside the requested range.
- In v2 only omission should disable a bound. Apply the same decimal rules
  and range to supplied bounds. Reject empty or repeated bounds and unknown
  parameters with `400`. Preserve `title` and `user_id`. Reversed bounds
  return an empty list. To find free ads, send both `min_price=0.00` and
  `max_price=0.00`. An upper bound alone would include negative prices.
- Keep amounts in cents throughout storage and business logic. Pass
  absent bounds separately from zero, for example as nullable SQL
  parameters. The v1 adapter can translate its zero sentinel to absence.
  Recheck query plans for both versions before sharing that filter code.
  `HEAD` follows its corresponding read without a body. Leave ownership,
  seller lookup and deletion unchanged.
- Share import receipts across versions. Hash the same ordered fields
  after converting prices to exact cents. Keep the [current retry
  window](README.md#retrying-a-batch) of **seven days from the first
  successful import**. During that window the same owner, key and
  ordered values return the original IDs. Changing a price by one cent
  under that key returns `409`. A retry does not restart the clock.
- Save the original payload, key and version for pending retries.
  Reuse that route to preserve legacy defaults and byte limits. Without
  a key, after seven days or if timing is uncertain, reconcile saved ads
  before resending. A receipt removed by cleanup can no longer prevent a
  duplicate. Never split or rekey a batch with an uncertain outcome.

## How to decide when to switch

1. **API and client teams** publish a separate v2 specification and
   fixtures before release. Test the strictest deployed v1 clients
   against unchanged responses. For both writes, verify SQL values and
   read them back through detail, list and equal bounds. Include zero,
   one cent, negatives, both endpoints of the range and the pairs above.
   With prices of −1, 0 and 1 cent, two zero bounds must return all three
   in v1 and only the free ad in v2. Omit both bounds to get all three.
   Expect `400` and no writes for overflow by one cent, `"1.005"`,
   `"1e2"`, numeric v2 prices and mixed fields. Exercise keyed retries
   both ways between versions. Lose the first reply and retry on day
   six. Verify identical IDs and no new rows, then `409` for a cent change.
   After seven days verify the client stops automatic retries. In a test
   database, run cleanup on day nine and confirm that resending the key
   can create new ads in either version. Test reconciliation instead of
   relying on a conflict.
2. **API and operations** deploy both contracts before enabling clients.
   Route v2 only to capable instances and separate cache keys by path.
   Test an old instance during rollout. A v2 request must fail explicitly
   if no capable instance is available. Never strip the prefix. Compare
   list throughput, p95 latency, CPU and response bytes with v1 at the
   same load and agree on budgets before enabling a canary.
3. **Web, mobile and operations** enable one client cohort at a time.
   Monitor version adoption, parse errors, unexpected empty results,
   retry conflicts and latency by version without logging payloads or
   keys. Stop on any cent or filter mismatch, duplicate publication or
   budget breach. Freeze adoption. Switch clients back to v1 only for
   operations that preserve the exact amount, filters and retry behavior.
   Keep a compatible v2 pool for installed clients and pending requests.
   Reconcile uncertain writes before resubmission.

   Rehearse rollback with the same −1, 0 and 1 cent listings. Repeat the
   free-only search with both v2 bounds set to `0.00`. It must still return
   only the zero-cent ad through v2. If v2 is unavailable, show the user
   an explicit error and keep their filters. Never translate a supplied
   zero bound to v1 or retry without it. Either would broaden the search.
4. **Product and support** announce any sunset only after supported apps,
   integrations and offline queues have migrated. Require no remaining
   v1 use across an agreed observation window covering the longest client
   upgrade and retry cycle. Keep v1 available if those conditions fail.

The executable checks for today's behavior are
[the price contract and filter tests](internal/cmd/ads-api/price_integration_test.go).
Run them with the [PostgreSQL test setup](README.md#postgresql-tests). The v2
checks above are acceptance criteria for a future change.
