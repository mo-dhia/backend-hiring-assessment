#!/usr/bin/env bash
# Build once. Inspect, scan and smoke-test those exact local images.
set -euo pipefail
export COMPOSE_PROJECT_NAME="adsbuild$(openssl rand -hex 8)"
tmp=$(mktemp -d)
scanner=docker.io/aquasec/trivy@sha256:6c905f47039ccead7e05e9c452b9a880e02d5a410d7eb6b70fa71fd9f7f54a36
export ADS_PORT=0 ADS_DB_PORT=0 COMPOSE_DISABLE_ENV_FILE=1 COMPOSE_FILE=docker-compose.yml
unset ADS_AUTH_ISSUER ADS_AUTH_INTROSPECTION_URL ADS_AUTH_CLIENT_ID ADS_AUTH_CLIENT_SECRET SSL_CERT_FILE SSL_CERT_DIR
cache=$(docker volume create)
cleanup() {
  docker compose down -v --rmi local --remove-orphans
  if [[ -s $tmp/volume ]]; then
    mapfile -t volumes < "$tmp/volume"
    docker volume rm -f "${volumes[@]}"
  fi
  docker volume rm "$cache"
  rm -rf "$tmp"
}
trap cleanup EXIT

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
mkdir "$tmp/images"
for service in ads-api users-api; do
  image="$COMPOSE_PROJECT_NAME-$service"
  test "$(docker inspect -f '{{.Config.User}}' "$image")" = 65532:65532
  docker run --rm --network none --entrypoint sh "$image" -ec \
    'for f in /issuer /issuer-ca.pem /key.pem; do test ! -e "$f"; done'
  docker run --rm --network none --entrypoint cat "$image" /service > "$tmp/$service"
  govulncheck -mode=binary "$tmp/$service"
  docker save "$image" -o "$tmp/images/$service.tar"
done

# Scan the images used in the smoke test without exposing the Docker daemon.
docker run --rm -v "$cache:/root/.cache/trivy" "$scanner" image --download-db-only --no-progress
for service in ads-api users-api; do
  docker run --rm --network none -v "$cache:/root/.cache/trivy" -v "$tmp/images:/images:ro" \
    "$scanner" image --skip-db-update --offline-scan --scanners vuln --pkg-types os \
    --severity HIGH,CRITICAL --no-progress --exit-code 1 --input "/images/$service.tar"
done
python3 .github/ci/smoke.py "$tmp/volume"
