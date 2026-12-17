"""Offline consumer contract for the pinned merge-guard checkout."""

import sys
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
from review import AppReview, GitHub, policy, read_policy

rules = read_policy(".github/merge-guard.toml")
assert rules.repository == "mikomiel/pr-guard" and rules.base_branch == "main"
assert rules.require_reviewed_head and not rules.carry_unchanged_diff
assert rules.gate_context == "review" and not rules.dependency_update_exemption
assert rules.required_checks == ("checks", "public-content", "dependency-review")
assert set(rules.ordinary_paths) == {
    "README.md", "CHANGELOG.md", "docs/usage.md", "internal/adapter/server.go", "cmd/pr-guard/main.go"
}
for path in (".github/workflows/ci.yml", "scripts/review.py", "go.mod", "AGENTS.md",
             "internal/adapter/server_test.go", "LICENSE", "SECURITY.md", "unknown"):
    assert not policy.ordinary(path, rules), path

head = "1" * 40
bot = {"type": "Bot", "id": 351676210, "login": "ecomwizards-gandalf[bot]"}
human = {"type": "User", "id": 7, "login": "maintainer"}


def approved(user, sha=head, edited=None):
    row = {"user": user, "id": 1, "state": "APPROVED", "commit_id": sha,
           "submitted_at": "2025-01-02T00:00:00Z",
           "edit_state": {"body": "Reviewed-Head: " + sha, "last_edited_at": edited}}
    with patch.object(GitHub, "reviews", return_value=[row]):
        rows = AppReview(rules).reviews(1)
    state, _ = policy.review_verdict(rows, head, "author", {7}, rules, "2025-01-01T00:00:00Z")
    return state == "success"


assert approved(bot) and not approved(human)
assert not approved(bot, "2" * 40) and not approved(bot, edited="2025-01-03T00:00:00Z")
assert not approved(dict(bot, id=8))
print("Review policy checks passed")
