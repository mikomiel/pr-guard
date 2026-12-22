#!/usr/bin/env bash
# Run from the repository root after committing, before publishing.
set -euo pipefail
gitleaks git --redact=100 --no-banner --log-opts='--all --diff-merges=first-parent' .
gitleaks dir --redact=100 --no-banner .
git log --all --format='%an %ae %cn %ce%n%B' | gitleaks stdin --redact=100 --no-banner
# Include every reachable blob, including deletions and merge resolutions.
blobs() {
  git rev-list --objects --all --no-object-names |
    git cat-file --batch-check='%(objecttype) %(objectname)' |
    awk '$1 == "blob" {print $2}' | git cat-file --batch
}
# Exercise the exact exception and require the scanner's findings exit code,
# not a configuration or input error, for each negative control.
scan_blobs() {
  gitleaks stdin --config scripts/blob-scan.toml --redact=100 --no-banner --exit-code 23 "$@"
}
checksum='golang.org/x/oauth2 v0.35.0 h1:'
checksum+='Mv2mzuHuZuY2+bkyWXIHMfhNdJAdwW3FuWeCPYN5GVQ='
printf 'prefix\n%s\nsuffix\n' "$checksum" | scan_blobs --log-level error
for sample in "${checksum%Q=}R=" "$checksum extra" "prefix $checksum" "api_key=$(printf example | sha256sum | cut -c1-32)"; do
  code=0
  scan_blobs --log-level error <<< "$sample" || code=$?
  if [[ $code != 23 ]]; then
    echo "Blob scanner regression check failed (exit $code)" >&2
    exit 1
  fi
done
blobs | scan_blobs
{
  git log --all --format='%an %ae %cn %ce%n%B' --name-only --diff-merges=first-parent
  blobs
} | python3 -I scripts/check_public.py
# The exception accepts any version, so compare each exempt line with the
# public checksum database. A well-formed but altered checksum must fail.
python3 -I scripts/check_sums_test.py
blobs | python3 -I scripts/check_sums.py
code=0
message=$(python3 -I scripts/check_sums.py <<< "${checksum%Q=}U=" 2>&1) || code=$?
if [[ $code != 1 || $message != *"checksum differs"* ]]; then
  echo "Checksum regression check failed (exit $code)" >&2
  exit 1
fi
