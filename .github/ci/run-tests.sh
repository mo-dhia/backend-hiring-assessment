#!/usr/bin/env bash
set -euo pipefail
: "${ADS_TEST_DATABASE_URL:?Use a disposable PostgreSQL database}"
log=$(mktemp)
trap 'rm -f "$log"' EXIT

GOFLAGS=-mod=readonly go test -race -count=1 -shuffle=on -v ./... | tee "$log"
if grep -E '^[[:space:]]*--- SKIP:' "$log"; then
  echo "CI requires all tests to run" >&2
  exit 1
fi

# Guard the database entry points. Go reports packages with no tests as success.
for suite in GetAdByID ConcurrentDeleteAdByID PriceFilters ImportAds ManualQuota ManualQuotaStore; do
  grep -q "^--- PASS: Test${suite}Postgres " "$log" || {
    echo "Missing PostgreSQL suite for $suite" >&2
    exit 1
  }
done

# The verifier is isolated from the public routes until activation.
for suite in VerifierConfig Introspect IntrospectHTTPS IntrospectCapacity; do
  grep -q "^--- PASS: Test$suite " "$log" || {
    echo "Missing verifier suite for $suite" >&2
    exit 1
  }
done
