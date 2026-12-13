#!/usr/bin/env bash
set -eo pipefail
# Keep go test and go list independent of user-configured filters and build tags.
export GOFLAGS=-mod=readonly
go test -race -count=1 -shuffle=on -json ./... | python3 -u .github/ci/check_tests.py
