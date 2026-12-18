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
for suite in GetAdByID DeleteAdByID ConcurrentDeleteAdByID DeleteCapacity PriceFilters ImportAds ManualQuota ManualQuotaStore \
  AuthenticatedWrites VerificationShutdown; do
  grep -q "^--- PASS: Test${suite}Postgres " "$log" || {
    echo "Missing PostgreSQL suite for $suite" >&2
    exit 1
  }
done

# Check the write protocol and issuer boundaries.
for suite in VerifierConfig Introspect IntrospectHTTPS IntrospectCapacity DeleteRequestBody EarlyWriteRejection \
  RequireAuth WriteAuthorization AuthConfig AuthDiagnostics; do
  grep -q "^--- PASS: Test$suite " "$log" || {
    echo "Missing write suite for $suite" >&2
    exit 1
  }
done
