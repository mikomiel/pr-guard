"""Check public text without printing the matching content. Read stdin as bytes."""

import re
import sys

rules = {
    "private-address": rb"\b(?:10\.\d{1,3}|192\.168|172\.(?:1[6-9]|2\d|3[01]))\.\d{1,3}\.\d{1,3}\b",
    "private-domain": rb"\b[a-z0-9][a-z0-9-]*\.(?:internal|lan|intranet)\b",
    "local-path": rb"/(?:home|opt|srv|root|Users)/[\w.-]+/",
    "host-number": rb"\bCT\d{2,5}\b",
}
patterns = {name: re.compile(rule, re.I) for name, rule in rules.items()}
found = False
for number, line in enumerate(sys.stdin.buffer, 1):
    for name, pattern in patterns.items():
        if pattern.search(line):
            print(f"line {number}: {name}", file=sys.stderr)
            found = True
sys.exit(int(found))
