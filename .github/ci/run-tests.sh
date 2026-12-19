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

# Prove the guard catches the missing ownership race with its parent still passing.
grep -vE "^[[:space:]]*--- PASS: $transfer \(" "$log" > "$tmp/incomplete"
grep -Eq '^--- PASS: TestConcurrentDeleteAdByIDPostgres \(' "$tmp/incomplete"
if failure=$(check_results "$tmp/incomplete" 2>&1) || [[ $failure != "Missing test result for $transfer" ]]; then
  echo "Expected the missing ownership transfer test to fail CI" >&2
  exit 1
fi
