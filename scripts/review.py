"""Require the App even for manual merges. Run only on protected main."""

import os
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / ".policy-engine"))
from merge_guard import engine, policy
from merge_guard.cli import read_policy
from merge_guard.github import GitHub


class AppReview(GitHub):
    def reviews(self, number):
        # A maintainer can veto or withdraw a veto, but cannot satisfy review.
        # Keep the decisive event in order; dropping it could revive an old veto.
        rows = super().reviews(number)
        for row in rows:
            if row["state"] == "APPROVED" and not policy.is_configured_reviewer(row["user"], self.policy):
                row["state"] = "DISMISSED"
        return rows


if __name__ == "__main__":
    rules = read_policy(".github/merge-guard.toml")
    if not engine.trusted_context(rules, "review"):
        sys.exit("Only the protected review workflow may publish statuses")
    engine.run_review(AppReview(rules, apply=True), rules, True, os.getenv("EVENT_HEAD"))
