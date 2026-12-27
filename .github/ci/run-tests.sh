#!/usr/bin/env bash
set -euo pipefail
: "${ADS_TEST_DATABASE_URL:?Use a disposable PostgreSQL database}"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
log=$tmp/tests

GOFLAGS=-mod=readonly go test -race -count=1 -shuffle=on -v ./... | tee "$log"
if grep -E '^[[:space:]]*--- SKIP:' "$log"; then
  echo "CI requires all tests to run" >&2
  exit 1
fi

# A parent can pass even after a critical subtest has been removed.
transfer=TestConcurrentDeleteAdByIDPostgres/former_owner_cannot_delete_after_transfer
queries=TestWriteAuthorization/queries
required=(
  TestGetAdByIDPostgres
  TestConcurrentDeleteAdByIDPostgres
  "$transfer"
  TestPriceFiltersPostgres
  TestImportAdsPostgres
  TestImportAdsPostgres/maximum
  TestImportAdsPostgres/empty_item
  TestManualQuotaPostgres
  TestManualQuotaPostgres/contention
  TestManualQuotaStorePostgres
  TestPriceContractPostgres
  TestOwnerFiltersPostgres
  TestImportLostCommitPostgres
  TestDeleteCapacityPostgres
  TestHandlerListAds/invalid_query
  TestEarlyWriteRejection/routing
  TestEarlyWriteRejection/uploads
  TestVerifierConfig
  TestIntrospect
  TestIntrospectHTTPS
  TestIntrospectCapacity
  TestDeleteAdByIDPostgres
  TestDeleteRequestBody
  TestEarlyWriteRejection
  TestAuthenticatedWritesPostgres
  TestVerificationShutdownPostgres
  TestRequireAuth
  TestWriteAuthorization
  TestAuthConfig
  TestAuthDiagnostics
  TestWriteAuthorization/public
  "$queries"
  TestWriteAuthorization/ordinary_queries
  TestWriteAuthorization/query_upload
  TestAuthenticatedWritesPostgres/identity
  TestAuthenticatedWritesPostgres/isolation
  TestAuthenticatedWritesPostgres/renewed_token
  TestAuthenticatedWritesPostgres/outage
  TestAuthenticatedWritesPostgres/revocation
  TestAuthenticatedWritesPostgres/cancel_delete
  TestAuthenticatedWritesPostgres/delete_body
)

check_results() {
  local name
  for name in "${required[@]}"; do
    if ! grep -Eq "^[[:space:]]*--- PASS: $name \(" "$1"; then
      echo "Missing test result for $name" >&2
      return 1
    fi
  done
}

check_results "$log"

# Check that a passing parent cannot hide a missing critical subtest.
for child in "$transfer" "$queries"; do
  grep -vE "^[[:space:]]*--- PASS: $child \(" "$log" > "$tmp/incomplete"
  grep -Eq "^--- PASS: ${child%/*} \(" "$tmp/incomplete"
  if failure=$(check_results "$tmp/incomplete" 2>&1) || [[ $failure != "Missing test result for $child" ]]; then
    echo "Expected the missing $child test to fail CI" >&2
    exit 1
  fi
done
