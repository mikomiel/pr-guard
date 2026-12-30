#!/usr/bin/env bash
# Prepare the entry of one release for the MCP registry, without publishing it.
#
#     scripts/registry_entry.sh VERSION OUTPUT_DIRECTORY
#
# Writes server.json with VERSION, and mcp-publisher, into the directory, and lets the
# registry validate the file. For Linux on x86-64.
set -euo pipefail

version=$1 out=$2
# To update the publisher, change both. Dependabot does not know this file.
publisher=v1.8.42
checksum=f4d61a0bff64fb829bb9be5baaa09e9d1fa3f63ada3f25d2017ce3a4109ba694

[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "$version is not MAJOR.MINOR.PATCH" >&2; exit 1; }
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
mkdir -p "$out"
sed "s/@VERSION@/$version/g" "$root/server.json" > "$out/server.json"

curl --fail --silent --show-error --location --retry 3 --output "$out/publisher.tar.gz" \
  "https://github.com/modelcontextprotocol/registry/releases/download/$publisher/mcp-publisher_linux_amd64.tar.gz"
echo "$checksum  $out/publisher.tar.gz" | sha256sum --check --quiet
tar -xzf "$out/publisher.tar.gz" -C "$out" mcp-publisher

"$out/mcp-publisher" validate "$out/server.json"
"$out/mcp-publisher" publish --help 2>&1 | grep -F -- --skip-existing >/dev/null
