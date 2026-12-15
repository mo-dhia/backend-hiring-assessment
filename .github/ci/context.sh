#!/usr/bin/env bash
# Exercise Docker's own ignore implementation on an isolated copy.
set -euo pipefail
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/context"
git ls-files -z | tar -cf - --null -T - | tar -xf - -C "$tmp/context"
mkdir "$tmp/context"/{.git,private}
touch "$tmp/context"/{.git/config,.env,private/notes.md,private/local.go}
touch "$tmp/context"/{ads,common,users}/.env.local
ln -s ../private/notes.md "$tmp/context/ads/ignored-link"
shopt -s globstar
for dir in "$tmp/context"/{ads,common,users}/**/; do
  mkdir "$dir/cache.go"
  touch "$dir/cache.go"/{.env,x.go}
done
git ls-files -- go.mod go.sum 'ads/*.go' 'common/*.go' 'users/*.go' ':!*_test.go' > "$tmp/expected"
docker build -f - --output "type=local,dest=$tmp/src" "$tmp/context" <<'BUILD'
FROM scratch
COPY . /
BUILD
find "$tmp/src" ! -type d -printf '%P\n' | LC_ALL=C sort > "$tmp/actual"
diff -u "$tmp/expected" "$tmp/actual"
test -z "$(find "$tmp/src" -type l -print -quit)"
while IFS= read -r file; do cmp "$file" "$tmp/src/$file"; done < "$tmp/expected"
cd "$tmp/src"
CGO_ENABLED=0 go build -mod=readonly ./ads/internal/cmd/ads-api ./users/internal/cmd/users-api
echo 'Verified the shared build context and compiled both APIs from its files.'
