#!/usr/bin/env bash
# Build once. Inspect, scan and smoke-test those exact local images.
set -euo pipefail
export COMPOSE_PROJECT_NAME="adsbuild$(openssl rand -hex 8)"
tmp=$(mktemp -d)
scanner=docker.io/aquasec/trivy@sha256:6c905f47039ccead7e05e9c452b9a880e02d5a410d7eb6b70fa71fd9f7f54a36
project=$COMPOSE_PROJECT_NAME
cache="$project-db"
# Match only this run's exact names. A partial build may have created just
# one tag, and the scanner cache may not exist yet.
artifacts() {
  local volumes tags tag
  volumes=$(docker volume ls -q) || return 1
  tags=$(docker image ls --format '{{.Repository}}:{{.Tag}}') || return 1
  if grep -Fxq "$1-db" <<<"$volumes"; then echo "volume $1-db"; fi
  for tag in "$1-control" "$1-ads-api" "$1-users-api"; do
    if grep -Fxq "$tag:latest" <<<"$tags"; then echo "image $tag:latest"; fi
  done
}

check_removed() {
  local left
  left=$(artifacts "$1") || { echo "Cannot verify cleanup for $1" >&2; return 1; }
  if [[ -n $left || -e $2 ]]; then
    printf 'Incomplete cleanup for %s (directory %s)\n%s\n' "$1" "$2" "$left" >&2
    return 1
  fi
}

cleanup() {
  local status=$? found kind name
  trap - EXIT
  if found=$(artifacts "$project"); then
    while read -r kind name; do
      if [[ -n $kind ]]; then docker "$kind" rm "$name" >/dev/null || status=1; fi
    done <<<"$found"
  else
    echo "Cannot list build resources for $project" >&2
    status=1
  fi
  rm -rf "$tmp" || status=1
  check_removed "$project" "$tmp" || status=1
  if ((status == 0)); then echo "Verified removal of scanner cache and build tags."; fi
  exit "$status"
}
trap cleanup EXIT

# Exercise the same exit trap with a failed scan and real disposable tags.
check_failure_cleanup() {
  local source="$project-ads-api" probe="$project-probe" dir="$tmp/aborted" status=0
  (
    project=$probe
    tmp=$dir
    trap cleanup EXIT
    mkdir "$tmp" || exit 1
    docker volume create "$project-db" >/dev/null || exit 1
    for tag in control ads-api users-api; do
      docker tag "$source" "$project-$tag" || exit 1
    done
    exit 73
  ) || status=$?
  check_removed "$probe" "$dir"
  test "$status" = 73
  echo "Verified cleanup after simulated scanner failure."
}
if [[ -n ${COSIGN_BINARY:-} ]]; then
  cp "$COSIGN_BINARY" "$tmp/cosign"
else
  curl -fsSL --retry 3 --max-time 360 -o "$tmp/cosign" \
    https://github.com/sigstore/cosign/releases/download/v3.1.6/cosign-linux-amd64
fi
echo "318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6  $tmp/cosign" | sha256sum -c -
chmod 700 "$tmp/cosign"
"$tmp/cosign" verify --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/aquasecurity/trivy/.github/workflows/reusable-release.yaml@refs/tags/v0.77.0 "$scanner"
docker compose build --no-cache ads-api users-api
check_failure_cleanup
mkdir "$tmp/saved"
for api in ads users; do
  image="$project-$api-api"
  docker image inspect "$image" --format '{{.Id}} {{.Config.User}}'
  test "$(docker run --rm --network none --entrypoint id "$image" -u)" = 65532
  docker run --rm --network none --entrypoint sh "$image" -ec \
    'test ! -e /src; if command -v go; then exit 1; fi; cat /lib/apk/db/installed' |
    awk '/^P:/{name=substr($0,3)} /^V:/{print name "-" substr($0,3)}'
  docker run --rm --network none --entrypoint cat "$image" /service > "$tmp/$api"
  docker save "$image" -o "$tmp/saved/$api.tar"
done
bash .github/ci/go-scan.sh "$tmp"

# Alter only the APK inventory in a throwaway layer, never the installed code.
mkdir "$tmp/fixture"
docker run --rm --network none --entrypoint cat "$project-ads-api" /lib/apk/db/installed |
  awk '/^P:zlib$/{z=1} !NF{z=0} z&&/^V:/{print "V:1.2.12-r1";next} {print}' > "$tmp/fixture/installed"
printf 'FROM %s\nCOPY installed /lib/apk/db/installed\n' "$project-ads-api" > "$tmp/fixture/Dockerfile"
docker build --network none -t "$project-control" "$tmp/fixture"
docker save "$project-control" -o "$tmp/saved/control.tar"
docker volume create "$cache"
docker run --rm -v "$cache:/root/.cache/trivy" "$scanner" image --download-db-only --timeout 12m --no-progress
docker run --rm --network none -v "$cache:/root/.cache/trivy" "$scanner" --version | tee "$tmp/version"
grep -Fx 'Version: 0.77.0' "$tmp/version"
grep 'UpdatedAt:' "$tmp/version"
version=$(docker run --rm --network none --entrypoint cat "$project-ads-api" /etc/alpine-release)
for name in control ads users; do
  status=0
  docker run --rm --network none -v "$tmp/saved:/data:ro" -v "$cache:/root/.cache/trivy" \
    "$scanner" image --skip-db-update --offline-scan --scanners vuln --pkg-types os --list-all-pkgs \
    --severity HIGH,CRITICAL --no-progress --exit-code 9 --format json --input "/data/$name.tar" \
    > "$tmp/$name.json" 2> "$tmp/$name.log" || status=$?
  cat "$tmp/$name.log"
  echo "$name Trivy exit $status"
  python3 .github/ci/scan-report.py "$tmp" "$name" "$version"
  if [[ $name == control ]]; then test "$status" = 9; else test "$status" = 0; fi
done
python3 -u .github/ci/smoke.py "$project" | tee "$tmp/smoke.log"
grep -Fxq 'Detected and removed leftover smoke image tags.' "$tmp/smoke.log"
# Neither scenario alone covers the other installation path.
grep -Fxq 'Delayed database initialization: verified failed TCP probe while socket was ready.' "$tmp/smoke.log"
grep -Fxq 'Recreated on the original volume, applied 003 once and verified replay.' "$tmp/smoke.log"
grep -Fxq 'Verified fresh manual publication schema and immediate opening.' "$tmp/smoke.log"
grep -Fxq 'Refused manual posting before migration 004.' "$tmp/smoke.log"
grep -Fxq 'Verified five manual posts, quota, imports and restart on fresh volume.' "$tmp/smoke.log"
grep -Fxq 'Verified five manual posts, quota, imports and restart on upgraded volume.' "$tmp/smoke.log"
grep -Fxq 'Verified upgrade pause on seed data and rollback of incomplete 004.' "$tmp/smoke.log"
grep -Fxq 'Verified reads, replay and new imports during the pause before restart.' "$tmp/smoke.log"
grep -Fxq 'Verified reads, replay and new imports during the pause after restart.' "$tmp/smoke.log"
grep -Fxq 'Verified 004 and persistent manual posting pause after database restart.' "$tmp/smoke.log"
grep -Fxq 'Refused quota upgrade with invalid receipt index.' "$tmp/smoke.log"
grep -Fxq 'Refused quota upgrade with set-returning receipt checksum.' "$tmp/smoke.log"
