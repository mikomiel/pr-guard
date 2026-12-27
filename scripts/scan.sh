#!/usr/bin/env bash
# Run from the repository root after committing, before publishing.
set -euo pipefail
# The scan uses only the settings below, never settings from the scanned files.
tools=$(mktemp -d)
trap 'rm -rf "$tools"' EXIT
mkdir "$tools/empty" "$tools/sample"
printf '[extend]\nuseDefault = true\n' > "$tools/default.toml"
cp scripts/blob-scan.toml "$tools/blobs.toml"
scan() {
  local config="$tools/$1"
  shift
  # Gitleaks also reads this path independently of --gitleaks-ignore-path.
  if [[ -e .gitleaksignore || -L .gitleaksignore ]]; then
    echo "Checkout .gitleaksignore is unsupported" >&2
    return 2
  fi
  gitleaks "$@" --config "$config" --redact=100 --no-banner --exit-code 23 \
    --ignore-gitleaks-allow --gitleaks-ignore-path "$tools/empty"
}
# Always scan stdin as text: start it with more text than one scanner read
# (100 kB). That read then ends at a blank line inside this lead.
lead() {
  printf 'text%.0s\n\n' {1..25000}
}
scan_text() {
  local config="$1"
  shift
  { lead; cat; } | scan "$config" stdin "$@"
}
scan default.toml git --log-opts='--all --diff-merges=first-parent' .
scan default.toml dir .
git log --all --format='%an %ae %cn %ce%n%B' | scan_text default.toml
# Include every reachable blob, including deletions and merge resolutions.
blobs() {
  git rev-list --objects --all --no-object-names |
    git cat-file --batch-check='%(objecttype) %(objectname)' |
    awk '$1 == "blob" {print $2}' | git cat-file --batch
}
# Exercise the exact exception and require the scanner's findings exit code,
# not a configuration or input error, for each negative control.
scan_blobs() {
  scan_text blobs.toml "$@"
}
checksum='golang.org/x/oauth2 v0.35.0 h1:'
checksum+='Mv2mzuHuZuY2+bkyWXIHMfhNdJAdwW3FuWeCPYN5GVQ='
printf 'prefix\n%s\nsuffix\n' "$checksum" | scan_blobs --log-level error
expect() {
  local want="$1" code=0
  shift
  "$@" || code=$?
  if [[ $code != "$want" ]]; then
    echo "Scanner regression check failed (exit $code, expected $want)" >&2
    exit 1
  fi
}
key="api_key=$(printf example | sha256sum | cut -c1-32)"
for sample in "${checksum%Q=}R=" "$checksum extra" "prefix $checksum" "$key"; do
  expect 23 scan_blobs --log-level error <<< "$sample"
done
# Settings inside a scanned directory must not change the result.
sample_scans() (
  cd "$tools/sample"
  expect "$1" scan default.toml dir --log-level error .
  expect "$1" scan_text default.toml --log-level error < sample.txt
  expect "$1" scan_blobs --log-level error < sample.txt
)
# The start of a stream must not decide whether the rest is scanned.
if (( $(lead | wc -c) <= 100000 )); then
  echo "The lead must be longer than one scanner read" >&2
  exit 1
fi
{ printf '     '; printf 'ustar %.0s' {1..60}; printf '\n%s\n' "$key"; } > "$tools/lead.txt"
expect 23 scan_text default.toml --log-level error < "$tools/lead.txt"
expect 23 scan_blobs --log-level error < "$tools/lead.txt"
printf '%s # gitleaks:%s\n' "$key" allow > "$tools/sample/sample.txt"
sample_scans 23
printf '[allowlist]\npaths = [".*"]\nregexes = [".*"]\n' > "$tools/sample/.gitleaks.toml"
sample_scans 23
touch "$tools/sample/.gitleaksignore"
sample_scans 2 2> "$tools/refusals" || { cat "$tools/refusals" >&2; exit 1; }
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
# The secret scan example of docs/cli.md needs gitleaks, which CI has only in the
# job that runs this script. Elsewhere "go test" runs the test.
if [[ ${CI:-} == true ]]; then
  PR_GUARD_NEED_GITLEAKS=1 GOTOOLCHAIN=auto go test -count=1 -v -run '^TestScanExample$' ./internal/hook |
    tee "$tools/example.log"
  # A test with another name would run nothing and pass.
  grep -q -- '^--- PASS: TestScanExample ' "$tools/example.log"
fi
