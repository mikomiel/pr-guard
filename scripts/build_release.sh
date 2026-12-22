#!/usr/bin/env bash
# Build the release archives: bash scripts/build_release.sh VERSION OUTPUT_DIRECTORY
# The same clean checkout, tag and Go version always give the same bytes.
set -euo pipefail
version=$1
mkdir -p "$2"
out=$(cd "$2" && pwd)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
export CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS='-mod=readonly -trimpath'
commit_time=$(git log -1 --format=%ct)
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  export GOOS=${target%/*} GOARCH=${target#*/}
  name="pr-guard_${version}_${GOOS}_${GOARCH}"
  mkdir -p "$stage/$name/licenses/go"
  go build -buildvcs=true -o "$stage/$name/pr-guard" ./cmd/pr-guard
  cp LICENSE README.md "$stage/$name/"
  # The program contains the Go standard library and these modules, so their
  # licenses go with it.
  cp "$(go env GOROOT)/LICENSE" "$stage/$name/licenses/go/"
  go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/pr-guard |
    sort -u | while read -r module directory; do
      mkdir -p "$stage/$name/licenses/$module"
      find "$directory" -maxdepth 1 -type f \( -iname 'LICENSE*' -o -iname 'NOTICE*' \) \
        -exec install -m 0644 -t "$stage/$name/licenses/$module" {} +
      if [[ -z $(ls "$stage/$name/licenses/$module") ]]; then
        echo "$module has no license file" >&2
        exit 1
      fi
    done
  tar --create --sort=name --format=ustar --mtime="@$commit_time" --mode='u=rwX,go=rX' \
    --owner=0 --group=0 --numeric-owner --directory "$stage" "$name" |
    gzip --no-name --best > "$stage/$name.tar.gz"
done
# An archive inside the checkout would mark the next program as modified.
mv "$stage"/*.tar.gz "$out/"
