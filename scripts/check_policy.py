"""Offline consumer contract for the pinned ExactMerge checkout."""

import re
import sys
from dataclasses import replace
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / ".policy-engine"))
from exactmerge import policy
from exactmerge.cli import read_policy

rules = read_policy(".github/exactmerge.toml")
assert rules.repository == "mikomiel/pr-guard" and rules.base_branch == "main"
assert rules.require_app_approval and rules.require_reviewed_head and rules.allow_clean_refresh and not rules.carry_unchanged_diff
assert rules.human_approval_below == "write"
assert rules.gate_context == "review" and not rules.dependency_update_exemption
assert rules.required_checks == ("checks", "public-content", "dependency-review")
assert set(rules.ordinary_paths) == {
    "README.md", "CHANGELOG.md", "docs/agent-setup.md", "docs/benchmarks.md",
    "docs/change-path.md", "docs/cli.md", "docs/clients.md", "docs/configuration.md",
    "docs/contract.md", "docs/quick-start.md", "docs/releases.md",
    "docs/upgrading.md", "docs/workspaces.md", "examples/backend/main.go",
    "cmd/pr-guard-bench/main.go",
    "internal/adapter/backend.go", "internal/adapter/example_test.go",
    "internal/contract/*.go", "internal/sandbox/*.go", "internal/sandbox/forge/*.go",
}
for path in ("docs/agent-setup.md", "docs/benchmarks.md", "docs/change-path.md",
             "docs/clients.md", "docs/configuration.md",
             "docs/quick-start.md", "docs/releases.md", "docs/upgrading.md",
             "docs/workspaces.md", "cmd/pr-guard-bench/main.go",
             "internal/contract/contract.go",
             "internal/contract/contract_test.go", "internal/sandbox/sandbox.go",
             "internal/sandbox/forge/forge.go", "internal/adapter/backend.go"):
    assert policy.ordinary(path, rules), path
for path in (".github/workflows/ci.yml", ".github/exactmerge.toml", "scripts/review.py",
             "scripts/check_policy.py", "go.mod", "go.sum", "AGENTS.md", "LICENSE", "SECURITY.md",
             "docs/security.md", "docs/usage/private/read-status.md", "docs/design/ownership-recovery.md",
             *(f"internal/adapter/{name}_test.go" for name in (
                 "conformance", "contract", "prepare", "preview", "publish", "reason")),
             ".release-please-manifest.json", "release-please-config.json",
             "internal/adapter/example.go", "internal/adapter/resolver.go", "internal/adapter/resolver_test.go",
             "internal/adapter/server.go", "internal/adapter/program.go", "internal/adapter/program_unix.go",
             "internal/adapter/program_test.go", "internal/adapter/new.go", "internal/adapter/AGENTS.md",
             "cmd/pr-guard/main.go", "cmd/pr-guard/backend.go", "cmd/pr-guard/main_test.go",
             "internal/backend/backend.go", "internal/backend/backend_test.go", "internal/config/config.go",
             "internal/store/store.go", "internal/contract/AGENTS.md", "internal/contract/testdata/fuzz/FuzzRead/1",
             "internal/nextstep/nextstep.go", "internal/nextstep/nextstep_test.go",
             "internal/sandbox/AGENTS.md", "internal/sandbox/other/x.go",
             "docs/usage/AGENTS.md", "docs/usage/SECURITY.md", "docs/usage/CLAUDE.md", "docs/usage/LICENSE.md",
             "cmd/pr-guard-bench/security_bench.go", "cmd/pr-guard-bench/permissions_bench.go",
             "cmd/pr-guard-bench/latency_status_test.go",
             "internal/adapter/server_test.go", "cmd/pr-guard-bench/main_test.go",
             "cmd/pr-guard-bench/security.go", "cmd/pr-guard-bench/helper/latency_x_bench.go",
             "docs/design/built-in-backend-trust.md", "unknown"):
    assert not policy.ordinary(path, rules), path

# The built-in backend handles configuration, tokens, Git, commands, forge writes,
# holds (which invoke the scanner before commenting), next-step logic, the check
# result and secret removal. A person merges all of it, and the command line.
# Only these code directories may appear in the list, also for a single file.
assert {p.rsplit("/", 1)[0] for p in rules.ordinary_paths if p.startswith(("cmd", "internal", "*"))} == {
    "cmd/pr-guard-bench", "internal/adapter", "internal/contract",
    "internal/sandbox", "internal/sandbox/forge"}
for package in ("internal/backend", "internal/checks", "internal/config", "internal/forge",
                "internal/forge/forgejo", "internal/gitcmd", "internal/hold", "internal/hook",
                "internal/nextstep", "internal/procgroup", "internal/publish", "internal/redact",
                "internal/secret", "internal/store", "internal/workspace", "cmd/pr-guard"):
    for name in ("x.go", "x_test.go", "testdata/x.json"):
        assert not policy.ordinary(f"{package}/{name}", rules), f"{package}/{name}"

# The sandbox can change without a person only while it is test code. Check every
# production Go file under cmd/ and internal/ (excluding internal/sandbox itself).
program = [
    path for root in ("cmd", "internal") for path in Path(root).rglob("*.go")
    if not path.name.endswith("_test.go") and path.parts[:2] != ("internal", "sandbox")
]
assert Path("internal/adapter/server.go") in program and Path("internal/backend/backend.go") in program
assert Path("internal/config/config.go") in program
assert Path("internal/hold/hold.go") in program and Path("internal/nextstep/nextstep.go") in program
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
assert gate.count("persist-credentials: false") == 2 and "mode: review" in gate

# Every place that states the engine revision must name the checked-out one, which CI
# and CONTRIBUTING.md read from the merge workflow. The shared workflows have their own pin.
advance = (workflows / "exactmerge-advance.yml").read_text()
assert 'workflows: ["exactmerge merge"]' in advance and "types: [completed]" in advance
assert "pull_request" not in advance and "ref: ${{ github.event.repository.default_branch }}" in advance
assert advance.count("persist-credentials: false") == 2 and "mode: advance" in advance
# The key is in an environment that only `main` can use; the token of the job only reads.
assert "      name: exactmerge-advance\n" in advance
assert "permissions:\n  contents: read\n\n" in advance and advance.count("permissions:") == 1

engine_head = Path(".policy-engine/.git/HEAD").read_text().strip()
assert re.fullmatch(r"[0-9a-f]{40}", engine_head), engine_head
for name in ("ci.yml", "release.yml", "release-archives.yml"):
    found = set(re.findall(r"mikomiel/merge-guard(?:/actions/[\w-]+)?@(\S+)", (workflows / name).read_text()))
    assert found == {engine_head}, (name, found, engine_head)
# GitHub does not redirect `uses:` after a repository rename, but it redirects a checkout. So the gate checks out
# the engine, and it works before and after the rename of the product repository.
engine = re.compile(
    r"          repository: mikomiel/merge-guard\n          ref: (\S+)  # \S+\n          path: \.exactmerge\n"
    r"          persist-credentials: false\n      - (?:id: \w+\n        )?uses: \./\.exactmerge\n"
)
for name in (rules.review_workflow, rules.merge_workflow, "exactmerge-advance.yml"):
    text = (workflows / name).read_text()
    assert engine.findall(text) == [engine_head] and text.count("./.exactmerge") == 1, name

_JOB_ID = re.compile(r"^[A-Za-z_][A-Za-z0-9_-]*$")
_YAML_KEY = re.compile(r"^([A-Za-z0-9_-]+):(?:[ \t]+(.*)|)$")
_YAML_RESERVED = {"null", "true", "false"}


def _strip_yaml_comment(line: str) -> str:
    quote = ""
    for index, ch in enumerate(line):
        if quote:
            if ch == quote:
                quote = ""
        elif ch in ("'", '"'):
            quote = ch
        elif ch == "#" and (index == 0 or line[index - 1].isspace()):
            return line[:index].rstrip()
    return line.rstrip()


def _parse_job_id(raw: str) -> str:
    token = raw.strip()
    if len(token) >= 2 and token[0] == token[-1] and token[0] in ("'", '"'):
        token = token[1:-1]
    elif token.lower() in _YAML_RESERVED:
        raise ValueError(f"invalid job id: {raw!r}")
    if not _JOB_ID.fullmatch(token):
        raise ValueError(f"invalid job id: {raw!r}")
    return token


def workflow_job_needs(text: str) -> dict[str, set[str]]:
    """Parse top-level job `needs` from a GitHub Actions workflow without PyYAML."""
    jobs: dict[str, set[str]] = {}
    in_jobs = found_jobs = False
    job_indent: int | None = None
    key_indent: int | None = None
    current_job: str | None = None
    seen_needs: set[str] = set()
    in_needs = False
    needs_indent: int | None = None

    def close_needs() -> None:
        nonlocal in_needs, needs_indent
        if in_needs and (current_job is None or not jobs[current_job]):
            raise ValueError(f"empty needs for job {current_job!r}")
        in_needs = False
        needs_indent = None

    for raw_line in text.splitlines():
        line = _strip_yaml_comment(raw_line)
        if not line:
            continue
        space_indent = len(line) - len(line.lstrip(" "))
        # Ignore lines nested under a non-`needs` key (for example `run: |` scripts)
        # before rejecting tab indentation.
        if in_jobs and key_indent is not None and not in_needs and space_indent > key_indent:
            continue
        leading = line[: len(line) - len(line.lstrip(" \t"))]
        if "\t" in leading:
            raise ValueError(f"tab indentation in workflow: {raw_line!r}")
        indent = len(leading)
        stripped = line[indent:]
        if in_jobs and indent == 0:
            close_needs()
            in_jobs = False
        if not in_jobs:
            if indent == 0 and stripped == "jobs:":
                if found_jobs:
                    raise ValueError("duplicate jobs section")
                in_jobs = found_jobs = True
            elif indent == 0 and stripped.startswith("jobs:"):
                raise ValueError(f"invalid jobs section: {raw_line!r}")
            continue
        if job_indent is None:
            job_indent = indent
        if indent < job_indent:
            raise ValueError(f"invalid indentation under jobs: {raw_line!r}")
        if indent == job_indent:
            close_needs()
            match = _YAML_KEY.fullmatch(stripped)
            if not match or match.group(2) is not None:
                raise ValueError(f"invalid job entry: {raw_line!r}")
            name = _parse_job_id(match.group(1))
            if name in jobs:
                raise ValueError(f"duplicate job: {name!r}")
            jobs[name] = set()
            current_job = name
            key_indent = None
            continue
        if key_indent is None:
            key_indent = indent
        if indent < key_indent:
            raise ValueError(f"invalid indentation in job {current_job!r}: {raw_line!r}")
        if in_needs and (indent > key_indent or stripped == "-" or stripped.startswith("- ")):
            if needs_indent is None:
                needs_indent = indent
            if indent != needs_indent or not stripped.startswith("- "):
                raise ValueError(f"invalid needs list item in job {current_job!r}: {raw_line!r}")
            jobs[current_job].add(_parse_job_id(stripped[2:]))
            continue
        if indent > key_indent:
            continue
        close_needs()
        match = _YAML_KEY.fullmatch(stripped)
        if not match or match.group(1) != "needs":
            continue
        if current_job in seen_needs:
            raise ValueError(f"duplicate needs for job {current_job!r}")
        seen_needs.add(current_job)
        value = match.group(2)
        if value is None:
            in_needs = True
            needs_indent = None
        elif value.startswith("["):
            if not value.endswith("]"):
                raise ValueError(f"unparseable needs list in job {current_job!r}: {raw_line!r}")
            inner = value[1:-1].strip()
            if not inner:
                raise ValueError(f"empty needs list in job {current_job!r}")
            jobs[current_job].update(_parse_job_id(item) for item in inner.split(","))
        else:
            jobs[current_job].add(_parse_job_id(value))
    close_needs()
    if not found_jobs:
        raise ValueError("missing jobs section")
    return jobs


def check_release_needs(text: str) -> None:
    release_needs = workflow_job_needs(text)
    assert {"pypi", "finalize"}.issubset(release_needs)
    assert "pypi" in release_needs["finalize"]
    assert release_needs["finalize"] - {"pypi"} <= release_needs["pypi"]
    assert {"binaries", "windows", "wheels"} <= release_needs["pypi"]


# PyPI uploads cannot be taken back, so `pypi` must wait for the archive, Windows,
# and wheel checks, and every job that `finalize` needs other than `pypi`.
check_release_needs((workflows / "release.yml").read_text())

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
      "reviews": reviews(bot), "head_committed_at": stamp, "base_changed_at": None,
      "final_approvers": None}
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
# After the bot, an outside author also needs a later approval of a person.
outside, later = dict(pr, final_approvers=[7]), dict(reviews(human)[0], id=2, submitted_at="2025-01-03T00:00:00Z")
assert policy.review_plan([dict(pr, final_approvers=None)], rules)[head][0] == "success"
assert policy.review_plan([outside], rules)[head] == ("pending", "outside_human_approval_required")
assert policy.review_plan([dict(outside, reviews=[*pr["reviews"], later])], rules)[head][0] == "success"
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
renamed = {"status": "renamed", "previous_filename": "scripts/review.py", "filename": "docs/benchmarks.md"}
assert decision(diff=dict(comparison, files=[renamed])) == (False, "sensitive_paths")
mixed = [*comparison["files"], {"status": "modified", "filename": ".github/exactmerge.toml"}]
assert decision(dict(pr, changed_files=2), diff=dict(comparison, files=mixed)) == (False, "sensitive_paths")
print("Review policy checks passed")
