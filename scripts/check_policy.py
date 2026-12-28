"""Offline consumer contract for the pinned merge-guard checkout."""

import re
import sys
from dataclasses import replace
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / ".policy-engine"))
from merge_guard import policy
from merge_guard.cli import read_policy

rules = read_policy(".github/merge-guard.toml")
assert rules.repository == "mikomiel/pr-guard" and rules.base_branch == "main"
assert rules.require_app_approval and rules.require_reviewed_head and not rules.carry_unchanged_diff
assert rules.gate_context == "review" and not rules.dependency_update_exemption
assert rules.required_checks == ("checks", "public-content", "dependency-review")
assert set(rules.ordinary_paths) == {
    "README.md", "CHANGELOG.md", "docs/usage.md", "docs/usage/read-*.md", "docs/benchmarks.md",
    "docs/change-path.md", "docs/cli.md", "docs/contract.md", "docs/quick-start.md",
    "docs/releases.md", "examples/backend/main.go",
    "cmd/pr-guard-bench/main.go", "cmd/pr-guard-bench/latency_*_bench.go",
    "internal/adapter/backend.go", "internal/adapter/example_test.go",
    "internal/backend/*.go", "internal/checks/*.go", "internal/contract/*.go",
    "internal/forge/*.go", "internal/forge/forgejo/*.go", "internal/gitcmd/*.go",
    "internal/hold/*.go", "internal/nextstep/*.go", "internal/procgroup/*.go",
    "internal/sandbox/*.go", "internal/sandbox/forge/*.go", "internal/store/*.go",
    "internal/workspace/*.go",
}
for path in ("docs/usage/read-status.md", "docs/benchmarks.md", "docs/change-path.md",
             "docs/quick-start.md", "docs/releases.md", "cmd/pr-guard-bench/main.go",
             "cmd/pr-guard-bench/latency_status_bench.go", "internal/contract/contract.go",
             "internal/contract/contract_test.go", "internal/sandbox/sandbox.go",
             "internal/sandbox/forge/forge.go", "internal/adapter/backend.go",
             "internal/backend/backend.go", "internal/checks/checks.go",
             "internal/forge/forge.go", "internal/forge/forgejo/forgejo.go",
             "internal/gitcmd/gitcmd.go", "internal/hold/hold.go",
             "internal/nextstep/nextstep.go", "internal/procgroup/procgroup_unix.go",
             "internal/store/store.go", "internal/workspace/create.go"):
    assert policy.ordinary(path, rules), path
for path in (".github/workflows/ci.yml", ".github/merge-guard.toml", "scripts/review.py",
             "scripts/check_policy.py", "go.mod", "go.sum", "AGENTS.md", "LICENSE", "SECURITY.md",
             "docs/security.md", "docs/usage/private/read-status.md", "docs/design/ownership-recovery.md",
             *(f"internal/adapter/{name}_test.go" for name in (
                 "conformance", "contract", "prepare", "preview", "publish", "reason")),
             ".release-please-manifest.json", "release-please-config.json",
             "internal/adapter/example.go", "internal/adapter/resolver.go", "internal/adapter/resolver_test.go",
             "internal/adapter/server.go", "internal/adapter/program.go", "internal/adapter/program_unix.go",
             "internal/adapter/program_test.go", "internal/adapter/new.go", "internal/adapter/AGENTS.md",
             "cmd/pr-guard/main.go", "cmd/pr-guard/backend.go", "cmd/pr-guard/main_test.go",
             "internal/config/config.go", "internal/hook/hook.go", "internal/publish/publish.go",
             "internal/redact/redact.go", "internal/secret/secret.go",
             "internal/contract/AGENTS.md", "internal/contract/testdata/fuzz/FuzzRead/1",
             "internal/sandbox/AGENTS.md", "internal/sandbox/other/x.go",
             "docs/usage/AGENTS.md", "docs/usage/SECURITY.md", "docs/usage/CLAUDE.md", "docs/usage/LICENSE.md",
             "cmd/pr-guard-bench/security_bench.go", "cmd/pr-guard-bench/permissions_bench.go",
             "cmd/pr-guard-bench/latency_status_test.go",
             "internal/adapter/server_test.go", "cmd/pr-guard-bench/main_test.go",
             "cmd/pr-guard-bench/security.go", "cmd/pr-guard-bench/helper/latency_x_bench.go",
             "docs/design/built-in-backend-trust.md", "unknown"):
    assert not policy.ordinary(path, rules), path

# The command line and the trust-boundary packages handle configuration, hooks,
# tokens, forge writes and secret removal. A person merges all of them.
# Only these code directories may appear in the list, also for a single file.
assert {p.rsplit("/", 1)[0] for p in rules.ordinary_paths if p.startswith(("cmd", "internal", "*"))} == {
    "cmd/pr-guard-bench", "internal/adapter", "internal/backend", "internal/checks",
    "internal/contract", "internal/forge", "internal/forge/forgejo", "internal/gitcmd",
    "internal/hold", "internal/nextstep", "internal/procgroup", "internal/sandbox",
    "internal/sandbox/forge", "internal/store", "internal/workspace"}
for package in ("internal/config", "internal/hook", "internal/publish",
                "internal/redact", "internal/secret", "cmd/pr-guard"):
    for name in ("x.go", "x_test.go", "testdata/x.json"):
        assert not policy.ordinary(f"{package}/{name}", rules), f"{package}/{name}"
for package in ("internal/backend", "internal/checks", "internal/forge",
                "internal/forge/forgejo", "internal/gitcmd", "internal/hold",
                "internal/nextstep", "internal/procgroup", "internal/store",
                "internal/workspace"):
    assert not policy.ordinary(f"{package}/testdata/x.json", rules), f"{package}/testdata/x.json"

# The sandbox can change without a person only while it is test code. Its own
# import test is in the same directory, so check it here too.
program = [path for root in ("cmd", "internal/adapter", "internal/backend", "internal/config", "internal/contract", "internal/store") for path in Path(root).rglob("*.go")
           if not path.name.endswith("_test.go")]
assert Path("internal/adapter/server.go") in program and Path("internal/backend/backend.go") in program
assert Path("internal/config/config.go") in program
for path in program:
    assert "internal/sandbox" not in path.read_text(), path

workflows = Path(".github/workflows")
relay = (workflows / "review-relay.yml").read_text()
gate = (workflows / rules.review_workflow).read_text()
assert "  pull_request:\n    branches: [main]\n    types: [opened, reopened, synchronize, ready_for_review, converted_to_draft, closed, edited]" in relay
assert "  pull_request_review:\n    types: [submitted, edited, dismissed]" in relay
# Without this event an old approval could look current until the next scheduled run.
assert ("    if: github.event_name != 'pull_request' || github.event.action != 'edited'"
        " || github.event.changes.base\n") in relay
assert "permissions: {}" in relay and relay.count("permissions:") == 1
assert "uses:" not in relay and "$" not in relay and relay.count("run:") == 1
assert relay.rstrip().endswith('- run: echo "Pull request or review event received"')
assert "pull_request_target" not in gate and "github.event.pull_request" not in gate
assert 'workflows: ["CI", "review relay"]' in gate and "types: [completed]" in gate
assert "  schedule:" in gate and "ref: ${{ github.event.repository.default_branch }}" in gate
assert gate.count("persist-credentials: false") == 1 and "mode: review" in gate

# Every place that states the engine revision must name the checked-out one, which CI
# and CONTRIBUTING.md read from the merge workflow. The shared workflows have their own pin.
revision = re.compile(r"mikomiel/merge-guard(?:/actions/[\w-]+)?@(\S+)")
engine_head = Path(".policy-engine/.git/HEAD").read_text().strip()
for name in ("ci.yml", "release.yml", "release-archives.yml", rules.review_workflow, rules.merge_workflow):
    assert set(revision.findall((workflows / name).read_text())) == {engine_head}, name

head = "1" * 40
bot = {"type": "Bot", "id": 351676210, "login": "ecomwizards-gandalf[bot]"}
human = {"type": "User", "id": 7, "login": "maintainer"}


def reviews(user, sha=head, edited=None):
    return [{"user": user, "id": 1, "state": "APPROVED", "commit_id": sha,
             "submitted_at": "2025-01-02T00:00:00Z",
             "edit_state": {"body": "Reviewed-Head: " + sha, "last_edited_at": edited}}]


def approved(user, sha=head, edited=None, rules=rules):
    rows = reviews(user, sha, edited)
    state, _ = policy.review_verdict(rows, head, "author", {7}, rules, "2025-01-01T00:00:00Z")
    return state == "success"


assert approved(bot) and not approved(human)
assert not approved(bot, "2" * 40) and not approved(bot, edited="2025-01-03T00:00:00Z")
assert not approved(dict(bot, id=8)) and not approved(bot, rules=replace(rules, reviewer_id=8))
# Without the key a maintainer could approve, so the key must stay on.
assert approved(human, rules=replace(rules, require_app_approval=False))
# Exercise the installed engine against fresh snapshots. All negative cases
# retain a previously green status to demonstrate that it cannot override them.
base = "2" * 40
stamp = "2025-01-01T00:00:00Z"
pr = {"number": 1, "title": "docs: say more", "body": "Why.",
      "state": "open", "draft": False, "user": {"login": "author"},
      "base": {"ref": "main", "repo": {"full_name": rules.repository}, "sha": base},
      "head": {"sha": head, "repo": {"full_name": rules.repository}},
      "mergeable": True, "mergeable_state": "clean", "changed_files": 1,
      "reviews": reviews(bot), "head_committed_at": stamp, "base_changed_at": None}
runs = [{"id": n, "name": name, "app": {"id": policy.ACTIONS_APP_ID}, "head_sha": head,
         "status": "completed", "conclusion": "success"}
        for n, name in enumerate(rules.required_checks, 1)]
statuses = [{"id": 1, "context": "review", "state": "success",
             "creator": {"login": "github-actions[bot]", "type": "Bot"}}]
comparison = {"base_commit": {"sha": base}, "merge_base_commit": {"sha": base}, "status": "ahead",
              "commits": [{"sha": head, "commit": {"committer": {"date": stamp}}}],
              "files": [{"status": "modified", "filename": "docs/benchmarks.md"}]}


def decision(pull=pr, checks=runs, diff=comparison):
    return policy.merge_decision(pull, pull["reviews"], checks, statuses, diff, set(), rules)


assert decision() == (True, "eligible")
assert policy.review_plan([dict(pr, reviews=[])], rules)[head][0] == "pending"
veto = dict(pr["reviews"][0], id=2, state="CHANGES_REQUESTED", submitted_at="2025-01-03T00:00:00Z")
for updated in (dict(pr, draft=True), dict(pr, reviews=[]), dict(pr, reviews=[*pr["reviews"], veto]),
                dict(pr, reviews=reviews(bot, "3" * 40)),
                dict(pr, reviews=reviews(bot, edited="2025-01-03T00:00:00Z")),
                dict(pr, reviews=[dict(pr["reviews"][0], state="DISMISSED")])):
    assert policy.review_plan([updated], rules)[head][0] != "success"
    assert not decision(updated)[0]
# A person merges a pull request from a fork, also when its paths are on the list.
fork = dict(pr, head=dict(pr["head"], repo={"full_name": "someone/pr-guard"}))
assert decision(fork) == (False, "pull_request_from_fork")
closed = dict(pr, state="closed")
assert not decision(closed)[0] and not policy.same_refs(pr, closed, rules)
assert not decision(dict(closed, state="open", reviews=[]))[0]
assert not policy.same_refs(pr, dict(pr, head={"sha": "3" * 40}), rules)
assert not policy.same_refs(pr, dict(pr, base=dict(pr["base"], sha="4" * 40)), rules)
assert decision(checks=[dict(runs[0], conclusion="failure"), *runs[1:]]) == (
    False, "required_check_not_success")
renamed = {"status": "renamed", "previous_filename": "scripts/review.py", "filename": "docs/usage/read-status.md"}
assert decision(diff=dict(comparison, files=[renamed])) == (False, "sensitive_paths")
mixed = [*comparison["files"], {"status": "modified", "filename": ".github/merge-guard.toml"}]
assert decision(dict(pr, changed_files=2), diff=dict(comparison, files=mixed)) == (False, "sensitive_paths")
print("Review policy checks passed")
