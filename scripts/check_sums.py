"""Check the module lines that blob-scan.toml exempts. Read raw blobs from stdin.

The exemption accepts any version, so each exempt line must also be in the
public Go checksum database. This needs network access to sum.golang.org.
"""

import re
import sys
import time
import tomllib
from http.client import HTTPException
from urllib.error import HTTPError
from urllib.request import urlopen


def lookup(module, version):
    """Retry only when the database is busy or unreachable, then fail."""
    for attempt in range(3):
        if attempt:
            time.sleep(pause)
        pause = 2
        try:
            with urlopen(f"https://sum.golang.org/lookup/{module}@{version}", timeout=30) as reply:
                return reply.read().split(b"\n")
        except HTTPError as error:
            if error.code != 429 and error.code < 500:
                sys.exit(f"{module} {version}: the public database answered {error.code}")
            after = error.headers.get("Retry-After", "")
            if after.isdecimal() and int(after) <= 10:
                pause = int(after)
            failure = error
        except (OSError, HTTPException) as error:
            failure = error
    sys.exit(f"{module} {version}: the public database is unavailable: {failure}")


def check(stream):
    with open("scripts/blob-scan.toml", "rb") as source:
        exemption, = tomllib.load(source)["rules"][0]["allowlists"][0]["regexes"]
    pattern = re.compile(exemption.encode())
    lines = {line.rstrip(b"\n") for line in stream if pattern.search(line)}
    if not lines:
        sys.exit("No exempt line was found")
    for line in sorted(lines):
        module, version, _ = line.decode().split(" ")
        if line not in lookup(module, version):
            sys.exit(f"{module} {version}: checksum differs from the public database")


if __name__ == "__main__":
    check(sys.stdin.buffer)
