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
blobs | gitleaks stdin --redact=100 --no-banner
{
  git log --all --format='%an %ae %cn %ce%n%B' --name-only --diff-merges=first-parent
  blobs
} | python3 -I scripts/check_public.py
