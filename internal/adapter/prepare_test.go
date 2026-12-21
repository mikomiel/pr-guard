package adapter

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only the fixture writes Git state. It owns this entire disposable directory,
// including the repository, and serializes preparation and handle resolution.
type sandbox struct {
	mu      sync.Mutex
	root    string
	parent  os.FileInfo
	source  os.FileInfo
	allowed map[Identity]bool
	lanes   map[string]reservation
}

type reservation struct {
	base  string
	owner Identity
	dir   os.FileInfo
	link  string
}

func gitFixture(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	return cmd
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitFixture(t.Context(), dir, args...).CombinedOutput()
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

func newSandbox(t *testing.T, owners ...Identity) *sandbox {
	t.Helper()
	root := t.TempDir()
	parent, err := os.Lstat(root)
	must(t, err)
	gitOutput(t, root, "init", "--bare", "--template=", "--initial-branch=main", "sample.git")
	cmd := gitFixture(t.Context(), filepath.Join(root, "sample.git"), "fast-import", "--quiet")
	cmd.Stdin = strings.NewReader(`commit refs/heads/main
committer Example <example@example.com> 1000000000 +0000
data 4
base
M 100644 inline note
data 4
seed

commit refs/heads/main
committer Example <example@example.com> 1000000001 +0000
data 3
tip
M 100644 inline note
data 5
hello
M 100644 inline remove
data 3
old
M 100644 inline docs/guide
data 4
read

done
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("import: %v: %s", err, out)
	}
	source, err := os.Lstat(filepath.Join(root, "sample.git"))
	must(t, err)
	s := &sandbox{root: root, parent: parent, source: source, allowed: map[Identity]bool{}, lanes: map[string]reservation{}}
	for _, owner := range owners {
		s.allowed[owner] = true
	}
	return s
}

func sameDir(path string, want os.FileInfo) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && os.SameFile(info, want)
}

func (s *sandbox) prepare(ctx context.Context, id Identity, repository, base string) contract.Response {
	args := fmt.Appendf(nil, `{"repository":%q,"base":%q}`, repository, base)
	return contract.Prepare(ctx, func(ctx context.Context, req contract.PrepareRequest) contract.Response {
		s.mu.Lock()
		defer s.mu.Unlock()
		refused := contract.Response{Version: 1, Outcome: contract.Refused}
		if !s.allowed[id] || req.Repository != "sample" || !sameDir(s.root, s.parent) {
			return refused
		}
		repo := filepath.Join(s.root, "sample.git")
		if !sameDir(repo, s.source) {
			return refused
		}
		tip, err := gitFixture(ctx, repo, "rev-parse", "--verify", "refs/heads/main^{commit}").Output()
		if err != nil || strings.TrimSpace(string(tip)) != req.Base {
			return refused
		}
		handle := fmt.Sprintf("work-%d", len(s.lanes)+1)
		path := filepath.Join(s.root, handle)
		// Git accepts an existing empty directory. Reserve the name first.
		if os.Mkdir(path, 0700) != nil {
			return refused
		}
		unknown := contract.Response{Version: 1, Outcome: contract.Uncertain}
		dir, err := os.Lstat(path)
		if err != nil || !dir.IsDir() || gitFixture(ctx, repo, "worktree", "add", "--detach", path, req.Base).Run() != nil {
			return unknown
		}
		link, err := os.ReadFile(filepath.Join(path, ".git"))
		if err != nil || !sameDir(path, dir) {
			return unknown
		}
		s.lanes[handle] = reservation{req.Base, id, dir, string(link)}
		return contract.Response{Version: 1, Outcome: contract.OK, Data: contract.Workspace{
			Repository: req.Repository, Base: req.Base, Handle: handle,
		}}
	}, 1, args)
}

func (s *sandbox) resolve(id Identity, handle string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resolveLocked(id, handle)
}

func (s *sandbox) resolveLocked(id Identity, handle string) string {
	w, ok := s.lanes[handle]
	if !ok || !s.allowed[id] || w.owner != id || !sameDir(s.root, s.parent) ||
		!sameDir(filepath.Join(s.root, "sample.git"), s.source) {
		return ""
	}
	path := filepath.Join(s.root, handle)
	if !sameDir(path, w.dir) {
		return ""
	}
	file := filepath.Join(path, ".git")
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	if link, err := os.ReadFile(file); err != nil || string(link) != w.link {
		return ""
	}
	return path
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
		if !ok || res.Outcome != contract.OK || s.resolve(owners[1-i], w.Handle) != "" {
			t.Fatalf("unexpected result or shared ownership: %+v", res)
		}
		paths[i] = s.resolve(owner, w.Handle)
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
	if s.resolve(owners[0], filepath.Base(paths[0])) != "" {
		t.Fatal("accepted substituted directory")
	}
	link := filepath.Join(paths[1], ".git")
	must(t, os.Rename(link, link+".saved"))
	must(t, os.Symlink(link+".saved", link))
	if s.resolve(owners[1], filepath.Base(paths[1])) != "" {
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
	s.prepare(t.Context(), owner, "sample", base)
	first := s.resolve(owner, "work-1")
	if first == "" || len(s.lanes) != 1 || s.resolve(owner, "../work-1") != "" {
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
		len(s.lanes) != 1 || gitOutput(t, repo, "worktree", "list", "--porcelain") != before {
		t.Fatal("failed preparation changed prior work")
	}
}
