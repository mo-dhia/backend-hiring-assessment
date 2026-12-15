#!/usr/bin/env bash
# The control is compiled and inspected only. Neither binary is executed.
set -euo pipefail
export GOTOOLCHAIN=local GOWORK=off GOSUMDB=sum.golang.org
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
govulncheck -version | tee "$tmp/version"
grep -Fx 'Go: go1.26.12' "$tmp/version"
grep -Fx 'Scanner: govulncheck@v1.11.0' "$tmp/version"
grep -Fx 'DB: https://vuln.go.dev' "$tmp/version"
grep -E '^DB updated: [0-9]{4}-' "$tmp/version"

scan() {
  local mode=$1 path=$2 expected=$3 status=0
  local flags=(-test)
  if [[ $mode == binary ]]; then flags=(-mode=binary); fi
  govulncheck "${flags[@]}" "$path" > "$tmp/result" 2>&1 || status=$?
  cat "$tmp/result"
  echo "$mode $path govulncheck exit $status"
  test "$status" = "$expected"
  if [[ $expected == 3 ]]; then
    grep -Fx '=== Symbol Results ===' "$tmp/result"
    grep -E '^Vulnerability #[0-9]+: GO-2022-1059$' "$tmp/result"
    grep -F 'Found in: golang.org/x/text@v0.3.7' "$tmp/result"
  else
    grep -Fx 'No vulnerabilities found.' "$tmp/result"
  fi
}
if [[ $1 == source ]]; then
  (
    cd "$tmp"
    cat >go.mod <<'MOD'
module example.org/scancheck
go 1.26
require golang.org/x/text v0.3.7
MOD
    cat >go.sum <<'SUM'
golang.org/x/text v0.3.7 h1:olpwvP2KacW1ZWvsR7uQhoyTYvKAupfQrRGBFM352Gk=
golang.org/x/text v0.3.7/go.mod h1:u+2+/6zg+i71rQMx5EYifcz6MCKuco9NR6JIITiCfzQ=
SUM
    printf '%s\n' 'package main' 'import "golang.org/x/text/language"' \
      'func main() { _,_,_ = language.ParseAcceptLanguage("en") }' >main.go
    CGO_ENABLED=0 go build -mod=readonly -o probe .
    scan source ./... 3
    scan binary ./probe 3
  )
  scan source ./... 0
else
  for api in ads users; do
    artifact="$1/$api"
    go version -m "$artifact" | tee "$tmp/build"
    grep -Fx "$artifact: go1.26.12" "$tmp/build"
    grep -Fx $'\tpath\t'"github.mpi-internal.com/leboncoin/backend-hiring-assessment/$api/internal/cmd/$api-api" "$tmp/build"
    sha256sum "$artifact"
    scan binary "$artifact" 0
  done
fi
