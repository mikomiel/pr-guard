package adapter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/sandbox"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := sandbox.Git(t.Context(), dir, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// fixture calls the sandbox through the contract, as an adapter would.
type fixture struct {
	*sandbox.Sandbox
	root string
}

// caller gives each connection a principal of its own, so that two connections
// share nothing.
func caller(id Identity) sandbox.Caller {
	return sandbox.Caller{Principal: fmt.Sprintf("owner-%x", id), Label: id}
}

func (s *fixture) Resolve(id Identity, handle string) string {
	return s.Sandbox.Resolve(caller(id), handle)
}

func newSandbox(t *testing.T, owners ...Identity) *fixture {
	t.Helper()
	root := t.TempDir()
	principals := make([]string, len(owners))
	for i, owner := range owners {
		principals[i] = caller(owner).Principal
	}
	s, err := sandbox.New(t.Context(), root, principals...)
	must(t, err)
	return &fixture{s, root}
}

func (s *fixture) prepare(ctx context.Context, id Identity, repository, base string) contract.Response {
	args := fmt.Appendf(nil, `{"repository":%q,"base":%q}`, repository, base)
	return contract.Prepare(ctx, func(ctx context.Context, req contract.PrepareRequest) contract.Response {
		return s.Prepare(ctx, caller(id), req)
	}, 1, args)
}

func TestPrepareIsolation(t *testing.T) {
	// Use the adapter's actual session labels without registering a write tool.
	ids := make(chan Identity, 2)
	server := resolvedServer(func(id Identity) Target {
		ids <- id
		return Target{Version: 1, Backend: Example}
	})
	var owners [2]Identity
	for i := range owners {
		ctx, client := connect(t, server)
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "lanes", Arguments: struct{}{}})
		if err != nil || result.IsError {
			t.Fatalf("lanes: %v, %v", result, err)
		}
		select {
		case owners[i] = <-ids:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	s := newSandbox(t, owners[:]...)
	repo := filepath.Join(s.root, "sample.git")
	base := gitOutput(t, repo, "rev-parse", "main")
	var paths [2]string
	for i, owner := range owners {
		res := s.prepare(t.Context(), owner, "sample", base)
		w, ok := res.Data.(contract.Workspace)
		if !ok || res.Outcome != contract.OK || s.Resolve(owners[1-i], w.Handle) != "" {
			t.Fatalf("unexpected result or shared ownership: %+v", res)
		}
		paths[i] = s.Resolve(owner, w.Handle)
		if paths[i] == "" || gitOutput(t, paths[i], "rev-parse", "HEAD") != base {
			t.Fatal("missing workspace or wrong revision")
		}
	}
	must(t, os.WriteFile(filepath.Join(paths[0], "note"), []byte("edited"), 0600))
	gitOutput(t, paths[0], "add", "note")
	if gitOutput(t, paths[0], "show", ":note") != "edited" || gitOutput(t, paths[1], "show", ":note") != "hello" ||
		gitOutput(t, paths[1], "status", "--porcelain") != "" {
		t.Fatal("worktrees or indexes not isolated")
	}
	must(t, os.Rename(paths[0], paths[0]+".saved"))
	must(t, os.Symlink(paths[1], paths[0]))
	if s.Resolve(owners[0], filepath.Base(paths[0])) != "" {
		t.Fatal("accepted substituted directory")
	}
	link := filepath.Join(paths[1], ".git")
	must(t, os.Rename(link, link+".saved"))
	must(t, os.Symlink(link+".saved", link))
	if s.Resolve(owners[1], filepath.Base(paths[1])) != "" {
		t.Fatal("accepted substituted Git metadata")
	}
}

func TestPrepareRefusals(t *testing.T) {
	owner := Identity{1}
	s := newSandbox(t, owner)
	repo := filepath.Join(s.root, "sample.git")
	base := gitOutput(t, repo, "rev-parse", "main")
	stale := gitOutput(t, repo, "rev-parse", "main^")
	check := func(id Identity, name, rev string, want contract.Outcome) {
		t.Helper()
		if res := s.prepare(t.Context(), id, name, rev); res.Outcome != want || res.Data != nil {
			t.Fatalf("expected %s, got %+v", want, res)
		}
	}
	check(Identity{2}, "sample", base, contract.Refused)
	check(owner, "other", base, contract.Refused)
	check(owner, "../sample", base, contract.Invalid)
	check(owner, "sample", stale, contract.Refused)
	// Lose the response after creation. Inspect the backend without replay.
	s.NewHandle = func() string { return "work-1" }
	s.prepare(t.Context(), owner, "sample", base)
	first := s.Resolve(owner, "work-1")
	if first == "" || s.Workspaces() != 1 || s.Resolve(owner, "../work-1") != "" {
		t.Fatal("unexpected workspace registry")
	}
	note := filepath.Join(first, "note")
	must(t, os.WriteFile(note, []byte("unfinished"), 0600))
	before := gitOutput(t, repo, "worktree", "list", "--porcelain")
	check(owner, "sample", stale, contract.Refused)
	must(t, os.Rename(repo, repo+".saved"))
	must(t, os.Symlink(repo+".saved", repo))
	check(owner, "sample", base, contract.Refused)
	must(t, os.Remove(repo)) // Only the symlink created above.
	must(t, os.Rename(repo+".saved", repo))
	next := filepath.Join(s.root, "work-2")
	s.NewHandle = func() string { return "work-2" }
	must(t, os.Mkdir(next, 0700))
	check(owner, "sample", base, contract.Refused)
	if entries, err := os.ReadDir(next); err != nil || len(entries) != 0 {
		t.Fatal("existing empty directory changed")
	}
	must(t, os.Rename(next, next+".saved"))
	must(t, os.Symlink(first, next))
	check(owner, "sample", base, contract.Refused)
	if link, err := os.Readlink(next); err != nil || link != first {
		t.Fatal("changed existing link")
	}
	if content, err := os.ReadFile(note); err != nil || string(content) != "unfinished" ||
		s.Workspaces() != 1 || gitOutput(t, repo, "worktree", "list", "--porcelain") != before {
		t.Fatal("failed preparation changed prior work")
	}
}
