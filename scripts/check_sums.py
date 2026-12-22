"""Check the module lines that blob-scan.toml exempts. Read raw blobs from stdin.

The exemption accepts any version, so each exempt line must also be in the
public Go checksum database. This needs network access to sum.golang.org.
"""

import re
import sys
import tomllib
import urllib.request

with open("scripts/blob-scan.toml", "rb") as source:
    exemption, = tomllib.load(source)["rules"][0]["allowlists"][0]["regexes"]
pattern = re.compile(exemption.encode())
lines = {line.rstrip(b"\n") for line in sys.stdin.buffer if pattern.search(line)}
for line in sorted(lines):
    module, version, _ = line.decode().split(" ")
    with urllib.request.urlopen(f"https://sum.golang.org/lookup/{module}@{version}", timeout=30) as reply:
        if line not in reply.read().split(b"\n"):
            sys.exit(f"{module} {version}: checksum differs from the public database")
if not lines:
    sys.exit("No exempt line was found")
