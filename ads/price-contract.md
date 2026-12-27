# Should we rename price_cents to a floating-point price?

I would keep `price_cents`. If Product wants to show €123.45, web and mobile can format `12345` cents today. A rename breaks every client reading the original name. Sending both fields adds bytes to every list item, can break strict decoders and forces us to resolve conflicting writes.

## Where cents disappear

Try these expressions in a JavaScript console.

```js
JSON.parse("70368744177664.01") === JSON.parse("70368744177664.02") // true
JSON.parse("9007199254740993") === JSON.parse("9007199254740992")   // true
```

The first pair differs by a cent even though both amounts fit exactly as integer cents in a JavaScript number. The second shows a limitation of the current API too. Clients supporting the full signed 64-bit range need a lossless parser before converting cents or IDs. Format with integer division and a two-digit remainder.

## If integrations need euros

First agree on currency, negative and free listings, range and precision with Product. Check actual stored values and the oldest supported apps. If a euro field is worth a migration, offer an opt-in version with decimal strings. Keep Go and PostgreSQL in cents. These routes are a proposal.

| Operation | Current | Proposed v2 |
| --- | --- | --- |
| Manual and import input | `"price_cents":12345` | `"price":"123.45"` |
| Detail and list output | `"price_cents":12345` | `"price":"123.45"` |
| Inclusive search | `/ads?min_price_cents=10000&max_price_cents=15000` | `/v2/ads?min_price=100.00&max_price=150.00` |

Require exactly one price per v2 item, with two fractional digits, an optional minus sign and no exponent, leading zeroes or negative zero. Accept `-92233720368547758.08` through `92233720368547758.07`. Parse digits into checked cents. Reject missing, mixed, duplicated or overprecise values with `400` before writing. If a numeric field is mandatory, first prove exact round trips for an agreed narrower range on every supported client and resolve any stored outliers.

Today a zero bound disables that side of the filter. In v2 only omission would disable it, so clients could select free listings with both bounds set to `0.00`. Reject empty, repeated or unknown filters. Current routes ignore well-formed unfamiliar filters.

## Verification and rollout

1. Keep the [current contract tests](internal/cmd/ads-api/price_integration_test.go) and [bigint filter cases](internal/cmd/ads-api/price_integration_test.go). Test both versions with zero, one cent, negatives, signed endpoints, overflow and adjacent values above 2^53. Check generated clients, list latency and query plans.
2. Use the same ordered cent values for [import receipts](import-retries.md). Test cross-version replay, a one-cent conflict and unchanged ID responses. Complete pending retries on their original route.
3. Deploy both versions before enabling a client cohort. Compare displayed, stored and filtered prices. Stop on mismatches or increased errors. Retire v1 only after checking traffic and agreeing on support for older apps.

**Rehearse rollback** with listings at -1, 0 and 1 cent. Two zero bounds return all three in v1 and only the free listing in v2. Fall back to v1 only when the amount, filters and retry behavior are identical. Keep searches with explicit zero bounds on v2 or show an error with the filters intact. Keep v2 available for pending retries.
