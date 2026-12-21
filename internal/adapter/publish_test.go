package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// The fixture owns both repositories and exclusively serializes their writers.
// Neither the destination nor the simulated check results come from the client.
type publisher struct {
	*sandbox
	remote, ref, checked string
	checks               map[string]string
	lose                 string
	commits, pushes      int
}

func matchesScope(changes []contract.Change, intended []string) bool {
	paths := make(map[string]bool)
	for _, c := range changes {
		switch c.Status {
		case "A ", "M ", "D ", "T ", "R ":
		default:
			return false // No implicit staging or unmerged entries.
		}
		paths[c.Path] = true
		if c.From != "" {
			paths[c.From] = true
		}
	}
	for _, path := range intended {
		if !paths[path] {
			return false
		}
		delete(paths, path)
	}
	return len(paths) == 0
}

func revision(ctx context.Context, dir, ref string) string {
	out, err := gitFixture(ctx, dir, "rev-parse", "--verify", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (p *publisher) publish(ctx context.Context, id Identity, req contract.PublishRequest) contract.Response {
	p.mu.Lock()
	defer p.mu.Unlock()
	refused := contract.Response{Version: req.Version, Outcome: contract.Refused}
	observed := p.previewLocked(ctx, id, contract.PreviewRequest{Version: req.Version, Handle: req.Handle})
	r, ok := observed.Data.(contract.Report)
	if !ok || observed.Outcome != contract.OK || r.Base != req.Base || r.Snapshot != req.Snapshot ||
		p.checked != r.Snapshot || !matchesScope(r.Changes, req.Paths) {
		return refused
	}
	for _, check := range r.Requirements {
		if p.checks[check.Name] != "passed" {
			return refused
		}
	}
	path := filepath.Join(p.root, req.Handle)
	// This fixture publishes a single detached change onto a pre-seeded branch.
	if p.ref != "refs/heads/"+req.Handle || req.ExpectedTip != req.Base ||
		revision(ctx, path, "refs/heads/main") != req.Base || revision(ctx, p.remote, "refs/heads/main") != req.Base ||
		revision(ctx, p.remote, p.ref) != req.ExpectedTip {
		return refused
	}
	// Only exit 1 means detached. A failed probe is not evidence.
	exit, ok := gitFixture(ctx, path, "symbolic-ref", "-q", "HEAD").Run().(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || ctx.Err() != nil {
		return refused
	}
	unknown := contract.Response{Version: req.Version, Outcome: contract.Uncertain}
	tree, err := gitFixture(ctx, path, "write-tree").Output()
	if err != nil {
		return unknown
	}
	// Import a synthetic object without depending on the contributor's identity.
	const who = "Example <example@example.com> 1000000002 +0000"
	cmd := gitFixture(ctx, path, "hash-object", "-w", "-t", "commit", "--stdin")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("tree %sparent %s\nauthor %s\ncommitter %s\n\nExample change\n", tree, req.Base, who, who))
	out, err := cmd.Output()
	if err != nil {
		return unknown
	}
	commit := strings.TrimSpace(string(out))
	p.commits++
	if gitFixture(ctx, path, "update-ref", "--no-deref", "HEAD", commit, req.Base).Run() != nil || revision(ctx, path, "HEAD") != commit {
		return unknown
	}
	evidence := contract.Publication{Handle: req.Handle, Base: req.Base, ExpectedTip: req.ExpectedTip, Snapshot: req.Snapshot, Commit: commit}
	unknown.Data = evidence
	if p.lose == "commit" {
		return unknown
	}
	p.pushes++
	err = gitFixture(ctx, path, "push", p.remote, commit+":"+p.ref).Run()
	if revision(ctx, p.remote, p.ref) != commit {
		return unknown
	}
	evidence.RemoteTip = commit
	if err != nil || p.lose == "push" {
		unknown.Data = evidence
		return unknown
	}
	return contract.Response{Version: req.Version, Outcome: contract.OK, Data: evidence}
}

func publicationFixture(t *testing.T) (*publisher, contract.PublishRequest) {
	t.Helper()
	s := newSandbox(t, Identity{1}, Identity{2})
	repo := filepath.Join(s.root, "sample.git")
	base := gitOutput(t, repo, "rev-parse", "main")
	w := s.prepare(t.Context(), Identity{1}, "sample", base).Data.(contract.Workspace)
	path := s.resolve(Identity{1}, w.Handle)
	if path == "" {
		t.Fatal("missing workspace")
	}
	gitOutput(t, path, "mv", "docs/guide", "guide")
	must(t, os.WriteFile(filepath.Join(path, "note"), []byte("updated"), 0600))
	gitOutput(t, path, "add", "note")
	r := s.preview(t.Context(), Identity{1}, w.Handle).Data.(contract.Report)
	p := &publisher{sandbox: s, remote: filepath.Join(s.root, "remote.git"), ref: "refs/heads/" + w.Handle,
		checked: r.Snapshot, checks: map[string]string{"test": "passed", "docs": "passed"}}
	gitOutput(t, s.root, "clone", "--bare", "--no-local", repo, p.remote)
	gitOutput(t, p.remote, "update-ref", p.ref, base)
	return p, contract.PublishRequest{Version: 1, Handle: w.Handle, Base: base, ExpectedTip: base,
		Snapshot: r.Snapshot, Paths: []string{"note", "guide", "docs/guide"}}
}

func (p *publisher) call(t *testing.T, id Identity, req contract.PublishRequest) contract.Response {
	t.Helper()
	args, err := json.Marshal(req)
	must(t, err)
	return contract.Publish(t.Context(), func(ctx context.Context, validated contract.PublishRequest) contract.Response {
		return p.publish(ctx, id, validated)
	}, req.Version, args)
}

func TestPublish(t *testing.T) {
	for _, lose := range []string{"none", "commit", "push"} {
		t.Run(lose, func(t *testing.T) {
			p, req := publicationFixture(t)
			p.lose = lose
			res := p.call(t, Identity{1}, req)
			e, ok := res.Data.(contract.Publication)
			path := p.resolve(Identity{1}, req.Handle)
			if !ok || p.commits != 1 || gitOutput(t, path, "rev-parse", "HEAD") != e.Commit ||
				gitOutput(t, path, "rev-parse", "HEAD^") != req.Base || gitOutput(t, path, "status", "--porcelain") != "" ||
				gitOutput(t, p.remote, "rev-parse", "main") != req.Base {
				t.Fatalf("bad commit: %+v", res)
			}
			tip := gitOutput(t, p.remote, "rev-parse", p.ref)
			if lose == "commit" {
				if p.pushes != 0 || tip != req.ExpectedTip || e.RemoteTip != "" || res.Outcome != contract.Uncertain {
					t.Fatal(res)
				}
				return
			}
			want := contract.OK
			if lose == "push" {
				want = contract.Uncertain
			}
			if res.Outcome != want || p.pushes != 1 || tip != e.Commit || e.RemoteTip != tip ||
				gitOutput(t, p.remote, "show", tip+":note") != "updated" || gitOutput(t, p.remote, "show", tip+":guide") != "read" {
				t.Fatalf("bad push: %+v", res)
			}
		})
	}
}

func TestPublishRefusals(t *testing.T) {
	p, req := publicationFixture(t)
	owner := Identity{1}
	path := p.resolve(owner, req.Handle)
	refuse := func(id Identity, intent contract.PublishRequest) {
		t.Helper()
		before := capture(t, p.root)
		res := p.call(t, id, intent)
		if res.Outcome != contract.Refused || res.Data != nil || p.commits != 0 || p.pushes != 0 || capture(t, p.root) != before {
			t.Fatalf("expected refusal without writes: %+v", res)
		}
	}
	refuse(Identity{2}, req)
	stale := gitOutput(t, path, "rev-parse", "HEAD^")
	bad := req
	bad.Base = stale
	refuse(owner, bad)
	bad = req
	bad.ExpectedTip = stale
	refuse(owner, bad)
	bad = req
	bad.Paths = req.Paths[:2] // Missing the original name of the renamed file.
	refuse(owner, bad)
	bad.Paths = append(req.Paths, "extra")
	refuse(owner, bad)
	p.checks["test"] = "failed"
	refuse(owner, req)
	p.checks["test"] = "passed"
	delete(p.checks, "docs")
	refuse(owner, req)
	p.checks["docs"] = "passed"
	for _, target := range []struct{ dir, ref string }{
		{path, "refs/heads/main"}, {p.remote, "refs/heads/main"}, {p.remote, p.ref},
	} {
		gitOutput(t, target.dir, "update-ref", target.ref, stale, req.Base)
		refuse(owner, req)
		gitOutput(t, target.dir, "update-ref", target.ref, req.Base, stale)
	}
	must(t, os.WriteFile(filepath.Join(path, "note"), []byte("new content"), 0600))
	gitOutput(t, path, "add", "note")
	refuse(owner, req)
	req.Snapshot = p.preview(t.Context(), owner, req.Handle).Data.(contract.Report).Snapshot
	refuse(owner, req) // Check results belong to the old snapshot.
	p.checked = req.Snapshot
	gitOutput(t, path, "symbolic-ref", "HEAD", "refs/heads/main")
	refuse(owner, req)
	gitOutput(t, path, "update-ref", "--no-deref", "HEAD", req.Base)
	// Keep paths and check evidence current so only the staging rule can refuse.
	refuseCurrent := func() {
		t.Helper()
		req.Snapshot = p.preview(t.Context(), owner, req.Handle).Data.(contract.Report).Snapshot
		p.checked = req.Snapshot
		refuse(owner, req)
	}
	must(t, os.WriteFile(filepath.Join(path, "note"), []byte("unstaged"), 0600))
	refuseCurrent()
	must(t, os.WriteFile(filepath.Join(path, "note"), []byte("new content"), 0600))
	must(t, os.WriteFile(filepath.Join(path, "extra"), []byte("untracked"), 0600))
	req.Paths = append(req.Paths, "extra")
	refuseCurrent()
}
