#!/usr/bin/env bash
set -euo pipefail
: "$ADS_TEST_DATABASE_URL"
query() { psql -XAtqv ON_ERROR_STOP=1 "$ADS_TEST_DATABASE_URL" -c "$1"; }
check() {
  local leaked
  leaked=$(query "SELECT nspname FROM pg_namespace WHERE NOT starts_with(nspname,'pg_')
    AND nspname NOT IN ('information_schema','public')") || return 2
  if [[ -n $leaked ]]; then
    printf 'Unremoved schemas:\n%s\n' "$leaked" >&2
    return 1
  fi
}
check
# Exercise the actual cleanup check against a schema outside any test prefix.
if [[ $1 == control ]]; then
  query 'CREATE SCHEMA cleanup_control'
  trap "query 'DROP SCHEMA cleanup_control'" EXIT
  rc=0
  check || rc=$?
  test "$rc" = 1
  query 'DROP SCHEMA cleanup_control'
  trap - EXIT
  check
  echo 'Verified detection and removal of a stray schema.'
fi
