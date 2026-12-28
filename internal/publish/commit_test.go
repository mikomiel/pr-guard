//go:build unix

package publish

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

func TestCommit(t *testing.T) {
	for name, test := range changes {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			test.change(f)
			parent := f.run("rev-parse", "HEAD")
			commit, err := f.commit(t.Context(), f.request(test.paths))
			f.do(err)
			if got := f.run("rev-parse", "HEAD", "HEAD~"); got != commit+"\n"+parent {
				t.Errorf("HEAD and parent %q", got)
			}
			// The empty tree: .gitattributes of the workspace counts for no file.
			if got := f.run("--attr-source=4b825dc642cb6eb9a060e54bf8d69288fbee4904",
				"status", "--porcelain", "--untracked-files=all"); got != "" {
				t.Errorf("status %q", got)
			}
		})
	}
}

// A refusal after the commit is built changes neither the index nor HEAD and
// leaves no lock.
func TestCommitRefused(t *testing.T) {
	var cancel context.CancelFunc
	unfinished := func(name string) func(*fixture) {
		return func(f *fixture) {
			f.do(os.WriteFile(filepath.Join(f.repo.GitDir, name), []byte(f.run("rev-parse", "HEAD")), 0o600))
		}
	}
	unfinishedDir := func(name string) func(*fixture) {
		return func(f *fixture) {
			f.do(os.Mkdir(filepath.Join(f.repo.GitDir, name), 0o700))
		}
	}
	for name, test := range map[string]struct {
		when, want string
		act        func(*fixture) // At the step when.
	}{
		"another writer stages": {"lock", ErrStale.Error(), func(f *fixture) { f.write("n", "n"); f.run("add", "n") }},
		"a merge starts":        {"lock", "is not finished", unfinished("MERGE_HEAD")},
		"a cherry-pick starts":  {"lock", "is not finished", unfinished("CHERRY_PICK_HEAD")},
		"a revert starts":       {"lock", "is not finished", unfinished("REVERT_HEAD")},
		"a rebase-merge starts": {"lock", "is not finished", unfinishedDir("rebase-merge")},
		"a rebase-apply starts": {"lock", "is not finished", unfinishedDir("rebase-apply")},
		"a sequencer starts":    {"lock", "is not finished", unfinishedDir("sequencer")},
		"the branch changes": {"lock", ErrStale.Error(), func(f *fixture) {
			f.run("checkout", "--quiet", "-b", "other")
		}},
		"HEAD moves": {"ref", ErrStale.Error(), func(f *fixture) {
			other := f.run("commit-tree", "-m", "other", "-p", "HEAD", "HEAD^{tree}")
			f.run("update-ref", "HEAD", strings.TrimSpace(other))
		}},
		"stopped": {"ref", context.Canceled.Error(), func(*fixture) { cancel() }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			edit(f)
			req := f.request("a")
			var ctx context.Context
			ctx, cancel = context.WithCancel(t.Context())
			defer cancel()
			before := ""
			at(t, test.when, func() {
				test.act(f)
				before = f.state() // The other writer's state stays.
			})
			commit, err := f.commit(ctx, req)
			if commit != "" || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("commit %q, error %v, want %q", commit, err, test.want)
			}
			if f.state() != before {
				t.Error("the index or HEAD changed")
			}
			if _, err := os.Lstat(filepath.Join(f.repo.GitDir, "index.lock")); !errors.Is(err, os.ErrNotExist) {
				t.Error("index.lock is left")
			}
		})
	}
}

// The first publication holds index.lock, so the second one does nothing.
func TestSecondPublication(t *testing.T) {
	f := newFixture(t)
	f.write("a", "new\n")
	req := f.request("a")
	at(t, "ref", func() {
		if _, err := f.commit(t.Context(), req); !errors.Is(err, gitcmd.ErrIndexLocked) {
			t.Errorf("second: %v", err)
		}
	})
	_, err := f.commit(t.Context(), req)
	f.do(err)
}

// The lock of another writer stays.
func TestLockedIndex(t *testing.T) {
	f := newFixture(t)
	edit(f)
	req := f.request("a")
	lock := filepath.Join(f.repo.GitDir, "index.lock")
	at(t, "lock", func() { f.do(os.WriteFile(lock, []byte("theirs"), 0o600)) })
	before := f.state()
	if _, err := f.commit(t.Context(), req); !errors.Is(err, gitcmd.ErrIndexLocked) {
		t.Fatalf("error %v", err)
	}
	if got, err := os.ReadFile(lock); err != nil || string(got) != "theirs" || f.state() != before {
		t.Errorf("lock %q, %v", got, err)
	}
}

func (f *fixture) commit(ctx context.Context, req contract.PublishRequest) (string, error) {
	return Commit(ctx, f.git, f.repo, req, Identity{"Ada", "ada@example.com"}, Identity{"Bot", "bot@example.com"},
		nil, func(string, string, map[string]string) error { return nil })
}
