"""Offline tests for check_sums.py."""

import io
import sys
from email.message import Message
from pathlib import Path
from unittest.mock import patch
from urllib.error import HTTPError, URLError

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_sums

line = b"golang.org/x/oauth2 v9.9.9 h1:" + b"A" * 43 + b"="


def answer(code, after=None):
    headers = Message()
    if after:
        headers["Retry-After"] = after
    return HTTPError("https://sum.golang.org", code, "synthetic", headers, None)


def run(*replies):
    """Return the exit message, the number of requests and the pauses."""
    replies = [io.BytesIO(r) if isinstance(r, bytes) else r for r in replies]
    with patch.object(check_sums, "urlopen", side_effect=replies) as requests, \
            patch.object(check_sums.time, "sleep") as sleep:
        try:
            message = check_sums.check([line + b"\n"])
        except SystemExit as stop:
            message = stop.code
    return message, requests.call_count, [call.args[0] for call in sleep.call_args_list]


good = b"1\n" + line + b"\n"
# Busy or unreachable: retry, and fail after the third attempt.
assert run(answer(429, "5"), answer(503, "3600"), good) == (None, 3, [5, 2])
assert run(URLError("synthetic"), TimeoutError(), good) == (None, 3, [2, 2])
message, requests, _ = run(answer(429), answer(500), URLError("synthetic"), good)
assert "unavailable" in message and requests == 3
# Unknown version or altered line: fail at once.
message, requests, _ = run(answer(404), good)
assert "404" in message and requests == 1
message, requests, _ = run(good.replace(b"A=", b"E="), good)
assert "checksum differs" in message and requests == 1
print("Checksum lookup tests passed")
