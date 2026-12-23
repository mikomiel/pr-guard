package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/sandbox"
)

type publisher struct {
	*sandbox.Publisher
	*fixture
}

func publicationFixture(t *testing.T) (*publisher, contract.PublishRequest) {
	t.Helper()
	s := newSandbox(t, Identity{1}, Identity{2})
	repo := filepath.Join(s.root, "sample.git")
	base := gitOutput(t, repo, "rev-parse", "main")
	w := s.prepare(t.Context(), Identity{1}, "sample", base).Data.(contract.Workspace)
	path := s.Resolve(Identity{1}, w.Handle)
	if path == "" {
		t.Fatal("missing workspace")
	}
	gitOutput(t, path, "mv", "docs/guide", "guide")
	must(t, os.WriteFile(filepath.Join(path, "note"), []byte("updated"), 0600))
	gitOutput(t, path, "add", "note")
	r := s.preview(t.Context(), Identity{1}, w.Handle).Data.(contract.Report)
	pub, err := sandbox.NewPublisher(t.Context(), s.Sandbox, w.Handle)
	must(t, err)
	pub.Checked = r.Snapshot
	pub.Checks = map[string]string{"test": "passed", "docs": "passed"}
	return &publisher{pub, s}, contract.PublishRequest{Version: 1, Handle: w.Handle, Base: base, ExpectedTip: base,
		Snapshot: r.Snapshot, Paths: []string{"note", "guide", "docs/guide"}}
}

func (p *publisher) call(t *testing.T, id Identity, req contract.PublishRequest) contract.Response {
	t.Helper()
	args, err := json.Marshal(req)
	must(t, err)
	return contract.Publish(t.Context(), func(ctx context.Context, validated contract.PublishRequest) contract.Response {
		return p.Publish(ctx, caller(id), validated)
	}, req.Version, args)
}

func TestPublish(t *testing.T) {
	for _, lose := range []string{"none", "commit", "push"} {
		t.Run(lose, func(t *testing.T) {
			p, req := publicationFixture(t)
			p.Lose = lose
			res := p.call(t, Identity{1}, req)
			e, ok := res.Data.(contract.Publication)
			path := p.fixture.Resolve(Identity{1}, req.Handle)
			if !ok || p.Commits != 1 || gitOutput(t, path, "rev-parse", "HEAD") != e.Commit ||
				gitOutput(t, path, "rev-parse", "HEAD^") != req.Base || gitOutput(t, path, "status", "--porcelain") != "" ||
				gitOutput(t, p.Remote, "rev-parse", "main") != req.Base {
				t.Fatalf("bad commit: %+v", res)
			}
			tip := gitOutput(t, p.Remote, "rev-parse", p.Ref)
			if lose == "commit" {
				if p.Pushes != 0 || tip != req.ExpectedTip || e.RemoteTip != "" || res.Outcome != contract.Uncertain {
					t.Fatal(res)
				}
				return
			}
			want := contract.OK
			if lose == "push" {
				want = contract.Uncertain
			}
			if res.Outcome != want || p.Pushes != 1 || tip != e.Commit || e.RemoteTip != tip ||
				gitOutput(t, p.Remote, "show", tip+":note") != "updated" || gitOutput(t, p.Remote, "show", tip+":guide") != "read" {
				t.Fatalf("bad push: %+v", res)
			}
		})
	}
}

func TestPublishRefusals(t *testing.T) {
	p, req := publicationFixture(t)
	owner := Identity{1}
	path := p.fixture.Resolve(owner, req.Handle)
	refuse := func(id Identity, intent contract.PublishRequest) {
		t.Helper()
		before := capture(t, p.root)
		res := p.call(t, id, intent)
		if res.Outcome != contract.Refused || res.Data != nil || p.Commits != 0 || p.Pushes != 0 || capture(t, p.root) != before {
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
	p.Checks["test"] = "failed"
	refuse(owner, req)
	p.Checks["test"] = "passed"
	delete(p.Checks, "docs")
	refuse(owner, req)
	p.Checks["docs"] = "passed"
	for _, target := range []struct{ dir, ref string }{
		{path, "refs/heads/main"}, {p.Remote, "refs/heads/main"}, {p.Remote, p.Ref},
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
	p.Checked = req.Snapshot
	gitOutput(t, path, "symbolic-ref", "HEAD", "refs/heads/main")
	refuse(owner, req)
	gitOutput(t, path, "update-ref", "--no-deref", "HEAD", req.Base)
	// Keep paths and check evidence current so only the staging rule can refuse.
	refuseCurrent := func() {
		t.Helper()
		req.Snapshot = p.preview(t.Context(), owner, req.Handle).Data.(contract.Report).Snapshot
		p.Checked = req.Snapshot
		refuse(owner, req)
	}
	must(t, os.WriteFile(filepath.Join(path, "note"), []byte("unstaged"), 0600))
	refuseCurrent()
	must(t, os.WriteFile(filepath.Join(path, "note"), []byte("new content"), 0600))
	must(t, os.WriteFile(filepath.Join(path, "extra"), []byte("untracked"), 0600))
	req.Paths = append(req.Paths, "extra")
	refuseCurrent()
}
