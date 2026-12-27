//go:build linux || darwin

package backend

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/store"
)

func (f *publishing) retire(session string) string {
	f.t.Helper()
	got := call(f.t, f.loaded(), session, "retire", `{"handle":"`+f.handle+`"}`)
	if strings.Contains(got, writeMarker) || strings.Contains(got, marker) || strings.Contains(got, f.root) {
		f.t.Error("the reply shows too much:", got)
	}
	return got
}

// stays expects a refusal that removed nothing.
func (f *publishing) stays(got string, parts ...string) {
	f.t.Helper()
	want(f.t, got, parts...)
	if _, err := os.Stat(filepath.Join(f.dir, ".git")); err != nil {
		f.t.Error("removed:", got)
	}
	want(f.t, f.lanes(), f.handle)
}

func (f *publishing) removed(got, kept string) {
	f.t.Helper()
	want(f.t, got, `"outcome":"ok"`, `"repository":"sample","handle":"`+f.handle+`","kept":[`+kept+`]`)
	if _, err := os.Lstat(f.dir); !os.IsNotExist(err) {
		f.t.Error("not removed", err)
	}
	if lanes := f.lanes(); strings.Contains(lanes, f.handle) {
		f.t.Error(lanes)
	}
	want(f.t, f.retire("one"), `"unknown_workspace"`)
}

func TestRetire(t *testing.T) {
	f := newPublishing(t)
	// Neither a write token nor a repeat is needed.
	if err := os.Remove(filepath.Join(f.root, "write-token")); err != nil {
		t.Fatal(err)
	}
	f.stays(f.retire("one"), `"local_changes"`, "uncommitted changes")
	f.stays(f.retire("two"), `"not_holder"`)
	f.stays(call(t, f.loaded(), "one", "retire", `{"handle":"`+f.handle+`","discard":"`+strings.Repeat("0", 64)+`"}`),
		`"invalid_request"`, `"invalid_value"`, `"field":"discard"`)
	if err := os.Remove(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Fatal(err)
	}

	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	lock, err := records.Lock(f.handle) // As run does.
	if err != nil {
		t.Fatal(err)
	}
	f.stays(f.retire("one"), `"busy"`)
	lock.Close()

	// Without the pull requests, nothing is removed. The fake forge has no
	// answer for another repository.
	old := f.configuration
	f.git("clone", "--quiet", "--bare", "owner/name.git", "owner/other.git")
	f.configuration = strings.Replace(old, `repository = "owner/name"`, `repository = "owner/other"`, 1)
	f.stays(f.retire("one"), `"backend_unavailable"`)
	f.configuration = old

	program := exec.Command("sleep", "60")
	program.Dir = f.dir
	if err := program.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { program.Process.Kill(); program.Wait() }
	defer stop()
	f.stays(f.retire("one"), `"busy"`, "a program uses the files")
	stop()
	f.removed(f.retire("one"), "")
}

func TestRetirePulls(t *testing.T) {
	f := newPublishing(t)
	f.published(f.publish("one", f.request()))
	f.stays(f.retire("one"), `"pull_request_open"`)

	// A second pull request from the branch, into another branch, counts too.
	f.pulls = append(f.pulls, fakePull{branch: f.handle, head: f.remote(), base: "release"})
	f.pulls[0].closed, f.pulls[0].head = true, f.remote()
	f.stays(f.retire("one"), `"pull_request_open"`)
	f.pulls = f.pulls[:1]
	f.pulls[0].closed = false

	// The pull request counts also after the target branch changed.
	f.git("-C", "owner/name.git", "branch", "next", "main")
	old := f.configuration
	f.configuration += "target_branch = \"next\"\n"
	f.stays(f.retire("one"), `"pull_request_open"`)
	f.configuration = old

	f.pulls[0].closed = true
	f.pulls[0].head = f.remote()
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
}

// retire settles an unfinished publication as publish does.
func TestRetireUnfinished(t *testing.T) {
	f := newPublishing(t)
	f.stop("pushed", f.request())
	f.pulls = nil
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
}

func TestRetireOnlyLocal(t *testing.T) {
	f := newPublishing(t)
	f.refusePush = true
	want(t, f.publish("one", f.request()), `"uncertain"`)
	f.stays(f.retire("one"), `"unresolved"`, "publish with empty paths")
}

// An interrupted refresh gets its own answer, not the one of a publication.
func TestRetireInterruptedRefresh(t *testing.T) {
	f := newPublishing(t)
	path := filepath.Join(f.state, "workspaces", f.handle+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	merge := `"merge":{"head":"` + f.base + `","commit":"` + f.base + `","base":"` + f.base + `"},"principal":`
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), `"principal":`, merge, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	got := f.retire("one")
	f.stays(got, `"unresolved"`, "Only refresh ends it.")
	if strings.Contains(got, "publish") {
		t.Error(got)
	}
}

// Git can lose the recorded commit, here without a push of it.
func TestRetireLostCommit(t *testing.T) {
	f := newPublishing(t)
	r := f.request()
	f.refusePush = true
	want(t, f.publish("one", r), `"uncertain"`)
	commit := f.out("-C", f.dir, "rev-parse", "HEAD")
	f.git("-C", f.dir, "reset", "--quiet", "--mixed", f.base)
	f.git("-C", f.dir, "reflog", "expire", "--expire=now", "--all")
	// The branch of somebody else makes the remote one that must be compared.
	f.git("-C", "seed", "push", "--quiet", filepath.Join(f.root, "owner/name.git"), "main:refs/heads/"+f.handle)
	f.git("--git-dir", filepath.Join(f.state, "clones", "sample.git"), "prune", "--expire=now")
	if exec.Command("git", "-C", f.dir, "cat-file", "-e", commit).Run() == nil {
		t.Fatal("the commit is not lost")
	}

	want(t, call(t, f.loaded(), "one", "claim", `{"handle":"`+f.handle+`"}`), `"outcome":"ok"`, `"unresolved":true`)
	want(t, call(t, f.loaded(), "one", "preview", `{"handle":"`+f.handle+`"}`), `"outcome":"ok"`)
	want(t, f.publish("one", finishing(r)), `"unresolved"`)
	f.stays(f.retire("one"), `"unresolved"`)
}

// The fetch brings back a lost commit that the remote branch has.
func TestRetireLostCommitOnBranch(t *testing.T) {
	f := newPublishing(t)
	f.stop("pushed", f.request())
	f.pulls = nil
	commit := f.remote()
	f.git("-C", f.dir, "reset", "--quiet", "--mixed", f.base)
	if err := os.Remove(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.git("-C", f.dir, "reflog", "expire", "--expire=now", "--all")
	f.git("--git-dir", filepath.Join(f.state, "clones", "sample.git"), "prune", "--expire=now")
	if exec.Command("git", "-C", f.dir, "cat-file", "-e", commit).Run() == nil {
		t.Fatal("the commit is not lost")
	}
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
}

// A pull request that the forge no longer has does not stop a removal.
func TestRetirePullGone(t *testing.T) {
	f := newPublishing(t)
	f.published(f.publish("one", f.request()))
	f.pulls = nil
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
}

// A commit that HEAD does not have can be named only by the record. So retire does
// not close the record, but publish does.
func TestRetireDroppedCommit(t *testing.T) {
	for name, published := range map[string]bool{"first": false, "after another": true} {
		t.Run(name, func(t *testing.T) {
			f := newPublishing(t)
			before, kept := f.base, ""
			if published {
				f.published(f.publish("one", f.request()))
				before, kept = f.remote(), `{"kind":"branch","name":"`+f.handle+`"}`
				f.pulls = nil
				f.put(filepath.Join(f.dir, "a.txt"), "more\n")
			}
			r := f.request()
			f.stop("committed", r)
			f.git("-C", f.dir, "reset", "-q", "--hard", before)
			f.git("-C", f.dir, "reflog", "expire", "--expire=now", "--all")
			f.stays(f.retire("one"), `"unresolved"`, "publish with empty paths")
			f.stays(f.retire("one"), `"unresolved"`)
			f.git("-C", f.dir, "update-ref", "-d", "ORIG_HEAD")
			f.publish("one", finishing(r)) // It closes the record, and can open the pull request again.
			f.pulls = nil
			f.removed(f.retire("one"), kept)
		})
	}
}
