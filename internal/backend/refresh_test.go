//go:build linux || darwin

package backend

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

func (f *publishing) refresh(parts ...string) string {
	f.t.Helper()
	got := f.call(f.loaded(), "one", "refresh", `{"handle":"`+f.handle+`"}`)
	if strings.Contains(got, writeMarker) || strings.Contains(got, f.root) {
		f.t.Error("the reply shows too much:", got)
	}
	want(f.t, got, parts...)
	return got
}

// advance commits a file to the target branch and returns the new tip.
func (f *publishing) advance(name, content string) string {
	f.t.Helper()
	f.put(filepath.Join(f.root, "seed", name), content)
	f.git("-C", "seed", "add", name)
	f.git("-C", "seed", "commit", "--quiet", "-m", "target")
	f.git("-C", "seed", "push", "--quiet", "../owner/name.git", "main")
	return f.out("-C", "seed", "rev-parse", "HEAD")
}

func (f *publishing) head() string {
	f.t.Helper()
	return f.out("-C", f.dir, "rev-parse", "HEAD")
}

func (f *publishing) content(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, name))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return string(data)
}

// unmoved expects that HEAD, the remote branch and the pushes are as before.
func (f *publishing) unmoved(act func()) {
	f.t.Helper()
	head, remote, pushes, status := f.head(), f.remote(), f.pushes, f.out("-C", f.dir, "status", "--porcelain")
	act()
	if f.head() != head || f.remote() != remote || f.pushes != pushes || f.out("-C", f.dir, "status", "--porcelain") != status {
		f.t.Error("changed:", f.head(), f.remote(), f.pushes)
	}
}

// publishedOnce is a workspace with one published commit.
func publishedOnce(t *testing.T) *publishing {
	t.Helper()
	f := newPublishing(t)
	f.published(f.publish("one", f.request()))
	return f
}

func TestRefreshFastForward(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.refresh(`"outcome":"ok"`, `"state":"current"`, `"base":"`+f.base+`"`, `"head":"`+f.base+`"`)
	target := f.advance("n.txt", "new\n")
	// Uncommitted files stay, and no branch is made.
	f.refresh(`"state":"updated"`, `"base":"`+target+`"`, `"head":"`+target+`"`, `"repository":"sample"`)
	if f.head() != target || f.content("a.txt") != "content\n" || f.content("n.txt") != "new\n" ||
		f.remote() != "" || f.pushes != 0 || len(f.pulls) != 0 {
		t.Error(f.head(), f.remote(), f.pushes, len(f.pulls))
	}
	f.refresh(`"state":"current"`)

	// Local changes that the new commits overlap are a conflict. An untracked
	// file alone is in the way.
	f.advance("a.txt", "theirs\n")
	f.unmoved(func() {
		f.refresh(`"outcome":"refused"`, `"reason":"local_changes"`, "a.txt")
	})
	f.git("-C", f.dir, "add", "a.txt")
	f.unmoved(func() {
		f.refresh(`"outcome":"ok"`, `"state":"conflicted"`, `"paths":["a.txt"]`, `"head":"`+target+`"`)
	})
	if f.content("a.txt") != "content\n" {
		t.Error(f.content("a.txt"))
	}
	// The preview and publish accept the result.
	f.git("-C", f.dir, "rm", "--quiet", "--cached", "a.txt")
	if err := os.Remove(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.refresh(`"state":"updated"`)
	f.put(filepath.Join(f.dir, "b.txt"), "mine\n")
	r := f.request()
	r.Paths = []string{"b.txt"}
	want(t, f.publish("one", r), `"outcome":"ok"`, `"pull_request":1`)
}

func TestRefreshPublished(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	published := f.remote()
	target := f.advance("n.txt", "new\n")
	got := f.refresh(`"outcome":"ok"`, `"state":"updated"`, `"base":"`+target+`"`)
	head := f.head()
	want(t, got, `"head":"`+head+`"`)
	if f.remote() != head || f.pushes != 2 || len(f.pulls) != 1 ||
		f.out("-C", f.dir, "log", "-1", "--format=%P %an") != published+" "+target+" agent" {
		t.Error(head, f.remote(), f.pushes, f.out("-C", f.dir, "log", "-1", "--format=%P %an"))
	}
	want(t, f.lanes(), `"base":"`+target+`"`, `"head":"`+head+`"`, `"unresolved":false`)
	f.unmoved(func() { f.refresh(`"state":"current"`) })

	// A new publication goes on top of the merge.
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	r := f.request()
	want(t, f.publish("one", r), `"outcome":"ok"`, `"pull_request":1`)

	// A remote branch with more commits is taken over, without a push.
	tip := f.moveBranch(f.remote())
	pushes := f.pushes
	f.refresh(`"state":"updated"`, `"head":"`+tip+`"`)
	if f.head() != tip || f.pushes != pushes {
		t.Error(f.head(), f.pushes)
	}
	want(t, f.lanes(), `"head":"`+tip+`"`)
}

func TestRefreshRefused(t *testing.T) {
	t.Parallel()
	t.Run("uncommitted changes", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		f.advance("n.txt", "new\n")
		f.put(filepath.Join(f.dir, "a.txt"), "more\n")
		f.unmoved(func() { f.refresh(`"outcome":"refused"`, `"reason":"local_changes"`) })
		if f.content("a.txt") != "more\n" {
			t.Error(f.content("a.txt"))
		}
	})
	t.Run("both have commits", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		f.moveBranch(f.base)
		f.unmoved(func() { f.refresh(`"reason":"requirements_not_met"`, "both have commits") })
	})
	t.Run("published commit dropped by force-push", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		c1 := f.remote()
		f.advance("n.txt", "new\n")
		f.pulls[0].head, f.pulls[0].closed = c1, true
		f.pulls = append(f.pulls, fakePull{branch: f.handle, head: f.base})
		f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle, f.base)
		f.unmoved(func() {
			f.refresh(`"outcome":"refused"`, `"reason":"requirements_not_met"`,
				"no longer has the published commit", "Prepare a new workspace")
		})
	})
	t.Run("own commit", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		f.advance("n.txt", "new\n")
		f.git("-C", f.dir, "commit", "--quiet", "--amend", "-m", "amended")
		f.unmoved(func() { f.refresh(`"reason":"requirements_not_met"`, "HEAD is not the commit") })
	})
	t.Run("closed pull request", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		f.advance("n.txt", "new\n")
		f.pulls[0].closed = true
		f.unmoved(func() { f.refresh(`"reason":"pull_request_closed","field":"handle"`) })
	})
	t.Run("pull requests cannot be read", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		f.advance("n.txt", "new\n")
		f.refuseList = true
		f.unmoved(func() { f.refresh(`"outcome":"refused"`, `"reason":"backend_unavailable"`) })
	})
	t.Run("remote branch is gone", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		f.advance("n.txt", "new\n")
		f.git("-C", "owner/name.git", "update-ref", "-d", "refs/heads/"+f.handle)
		f.unmoved(func() { f.refresh(`"reason":"requirements_not_met"`, "empty paths") })
	})
	t.Run("commit in the target branch", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		f.git("-C", "seed", "fetch", "--quiet", "../owner/name.git", f.handle)
		f.git("-C", "seed", "merge", "--quiet", "FETCH_HEAD")
		f.advance("n.txt", "new\n")
		f.unmoved(func() { f.refresh(`"reason":"pull_request_closed"`) })
	})
	t.Run("no pull request yet", func(t *testing.T) {
		t.Parallel()
		f := newParallelPublishing(t)
		f.stop("pushed", f.request())
		f.unmoved(func() { f.refresh(`"reason":"requirements_not_met"`, "empty paths") })
	})
	t.Run("commit without a remote branch", func(t *testing.T) {
		t.Parallel()
		f := newParallelPublishing(t)
		f.stop("committed", f.request())
		f.advance("n.txt", "new\n")
		f.unmoved(func() { f.refresh(`"reason":"requirements_not_met"`, "empty paths") })
	})
	t.Run("a check", func(t *testing.T) {
		t.Parallel()
		f := publishedOnceParallel(t)
		f.advance("n.txt", "new\n")
		f.script("rule", `echo '{"version":1,"result":"refused","text":"not now"}'`)
		f.unmoved(func() { f.refresh(`"outcome":"refused"`, `"reason":"requirements_not_met"`, "not now") })
		want(t, f.lanes(), `"base":"`+f.base+`"`)
	})
}

// stopGit makes every later Git command with these words fail, until the
// returned function is called. It stops a move between two of its steps.
func (f *publishing) stopGit(words string) func() {
	f.t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		f.t.Fatal(err)
	}
	dir, path := f.t.TempDir(), os.Getenv("PATH")
	script := "#!/bin/sh\ncase \"$*\" in *' " + words + " '*) exit 1;; esac\nexec '" + bin + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.t.Setenv("PATH", dir+string(os.PathListSeparator)+path)
	return func() { f.t.Setenv("PATH", path) }
}

// A refresh finishes an interrupted merge also if the pull request has closed
// since.
func TestRefreshInterruptedThenClosed(t *testing.T) {
	f := publishedOnce(t)
	published := f.head()
	target := f.advance("n.txt", "new\n")
	restore := f.stopGit("update-ref HEAD")
	f.refresh(`"outcome":"uncertain"`)
	restore()
	if f.head() != published {
		t.Fatal("HEAD moved")
	}
	f.pulls[0].closed = true
	f.refresh(`"reason":"pull_request_closed"`)
	if got := f.out("-C", f.dir, "log", "-1", "--format=%P"); got != published+" "+target || f.pushes != 1 {
		t.Error(got, f.pushes)
	}
	if f.record()["merge"] != nil {
		t.Error("the merge is still recorded")
	}

	// Only the workspace has the merge now, so a removal needs discard.
	merged := f.head()
	want(t, f.lanes(), `"unresolved":true`)
	f.stays(f.retire("one"), `"unresolved"`, "Call refresh again. If the pull request has closed, give the work up by retire with discard.")
	want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`)
	saved, _ := filepath.Glob(filepath.Join(f.state, "archives", "*.tar"))
	if len(saved) != 1 {
		t.Fatal(saved)
	}
	if content, err := os.ReadFile(saved[0]); err != nil || !bytes.Contains(content, []byte(merged)) {
		t.Error("the archive does not name the merge", err)
	}
	if lanes := f.lanes(); strings.Contains(lanes, f.handle) {
		t.Error(lanes)
	}
}

// record is the stored record of the workspace.
func (f *publishing) record() map[string]any {
	f.t.Helper()
	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		f.t.Fatal(err)
	}
	defer records.Close()
	var record map[string]any
	if err := records.Read(f.handle, 1, &record); err != nil {
		f.t.Fatal(err)
	}
	return record
}

// A commit that an interrupted publication left in the workspace is pushed with
// its checks, also if the target branch has not moved.
func TestRefreshUnpushedCommit(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	f.stop("committed", f.request())
	commit := f.head()
	f.script("rule", `echo '{"version":1,"result":"refused","text":"not now"}'`)
	f.unmoved(func() { f.refresh(`"outcome":"refused"`, "not now") })
	want(t, f.lanes(), `"unresolved":true`)
	f.script("rule", `echo '{"version":1,"result":"passed"}'`)
	f.refresh(`"outcome":"ok"`, `"state":"updated"`, `"head":"`+commit+`"`)
	if f.remote() != commit || f.pushes != 2 {
		t.Error(f.remote(), f.pushes)
	}
	want(t, f.lanes(), `"unresolved":false`, `"head":"`+commit+`"`)
}

// After a lost reply, a repeat goes on from the workspace and the remote branch.
func TestRefreshInterrupted(t *testing.T) {
	t.Parallel()
	for at, state := range map[string]string{"merged": "updated", "pushed": "current"} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			f := publishedOnceParallel(t)
			f.advance("n.txt", "new\n")
			f.interrupt(at, func() { f.refresh() })
			head := f.head()
			want(t, f.lanes(), `"unresolved":true`)
			f.refresh(`"outcome":"ok"`, `"state":"`+state+`"`, `"head":"`+head+`"`)
			if f.remote() != head || f.pushes != 2 {
				t.Error(f.remote(), f.pushes)
			}
			want(t, f.lanes(), `"unresolved":false`)
		})
	}
}

// A publication below an unpushed merge does not confirm the merge.
func TestRefreshInterruptedOnUnpublished(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	f.stop("committed", f.request())
	commit, remote := f.head(), f.remote()
	f.advance("n.txt", "new\n")
	f.interrupt("merged", func() { f.refresh() })
	merge := f.head()
	want(t, f.publish("one", finishing(f.request())), `"reason":"requirements_not_met"`, "Call refresh")
	if f.remote() != remote {
		t.Error("pushed:", f.remote())
	}
	want(t, f.lanes(), `"unresolved":true`)

	// Without the merge at HEAD, the record is the last thing that names it.
	f.git("-C", f.dir, "reset", "--quiet", "--hard", commit)
	want(t, f.publish("one", finishing(f.request())), `"outcome":"ok"`)
	want(t, f.lanes(), `"unresolved":true`)

	f.git("-C", f.dir, "reset", "--quiet", "--hard", merge)
	f.refresh(`"outcome":"ok"`, `"state":"updated"`, `"head":"`+merge+`"`)
	if f.remote() != merge {
		t.Error(f.remote(), merge)
	}
	want(t, f.lanes(), `"unresolved":false`)
}

// Each write that reads the pushed commit on the remote branch ends the doubt,
// also one that is refused.
func TestRefreshPushSettled(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("n.txt", "new\n")
	f.interrupt("pushed", func() { f.refresh() })
	want(t, f.publish("one", finishing(f.request())), `"outcome":"refused"`, "not the recorded one")
	want(t, f.lanes(), `"unresolved":false`)
}

func TestRefreshUncertainPush(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("n.txt", "new\n")
	f.refusePush = true
	got := f.refresh(`"outcome":"uncertain"`, `"state":"updated"`)
	want(t, got, `"head":"`+f.head()+`"`)
	want(t, f.lanes(), `"unresolved":true`)
	// publish with empty paths cannot finish it and says what does.
	want(t, f.publish("one", finishing(f.request())), `"reason":"requirements_not_met"`, "Call refresh")
	f.script("rule", `echo '{"version":1,"result":"refused","text":"not now"}'`)
	f.refresh(`"reason":"requirements_not_met"`, "not now", "prepare a new workspace")
	want(t, f.lanes(), `"unresolved":true`)
	f.script("rule", `echo '{"version":1,"result":"passed"}'`)
	f.refusePush = false
	f.refresh(`"outcome":"ok"`, `"state":"updated"`)
	if f.remote() != f.head() {
		t.Error(f.remote())
	}
	want(t, f.lanes(), `"unresolved":false`)
}

// A push that the forge refuses after the move is repeated by refresh, not publish.
func TestRefreshRefusedPush(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("n.txt", "new\n")
	f.denyPush = http.StatusForbidden
	f.refresh(`"outcome":"uncertain"`)
	f.refresh(`"outcome":"refused"`, "then call refresh again")
	f.denyPush = 0
	f.refresh(`"outcome":"ok"`)
	if f.remote() != f.head() {
		t.Error(f.remote(), f.head())
	}
}

// A publication on top of an unpushed merge pushes both.
func TestRefreshPublishOnTop(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("n.txt", "new\n")
	f.refusePush = true
	f.refresh(`"outcome":"uncertain"`)
	f.refusePush = false
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	want(t, f.publish("one", f.request()), `"outcome":"ok"`)
	want(t, f.lanes(), `"unresolved":false`)
}

// What changes while a check runs stops the refresh before it changes anything.
func TestRefreshChangedByCheck(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		target, script string
		want           []string
	}{
		"untracked file": {"n.txt", `echo mine >DIR/n.txt`, []string{`"reason":"local_changes"`, "n.txt"}},
		"tracked file":   {"t.txt", `echo mine >DIR/t.txt`, []string{`"state":"conflicted"`, `"paths":["t.txt"]`}},
		"commit": {"n.txt", `env -i PATH="$PATH" GIT_AUTHOR_NAME=a GIT_AUTHOR_EMAIL=a@example.com GIT_COMMITTER_NAME=a ` +
			`GIT_COMMITTER_EMAIL=a@example.com git -C DIR commit --quiet --allow-empty -m mine`,
			[]string{`"reason":"requirements_not_met"`, "HEAD of the workspace has moved"}},
		"index.lock": {"n.txt", `: >"$(env -i PATH="$PATH" git -C DIR rev-parse --absolute-git-dir)/index.lock"`,
			[]string{`"reason":"busy"`}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := publishedOnceParallel(t)
			base := f.advance("t.txt", "one\n")
			f.refresh(`"state":"updated"`)
			f.advance(test.target, "theirs\n")
			remote, pushes := f.remote(), f.pushes
			f.script("rule", strings.ReplaceAll(test.script, "DIR", f.dir)+
				"\n"+`echo '{"version":1,"result":"passed"}'`)
			f.refresh(test.want...)
			if f.remote() != remote || f.pushes != pushes {
				t.Error(f.remote(), f.pushes)
			}
			want(t, f.lanes(), `"unresolved":false`, `"base":"`+base+`"`)
		})
	}
}

// A push of the target tip to the branch adds no commit, so no check runs.
func TestRefreshBranchWithoutCommits(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle, f.base)
	if err := os.Remove(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	target := f.advance("n.txt", "new\n")
	f.script("rule", `echo '{"version":1,"result":"refused","text":"not now"}'`)
	f.refresh(`"outcome":"ok"`, `"state":"updated"`, `"head":"`+target+`"`)
	if f.remote() != target {
		t.Error(f.remote())
	}
}

func TestRefreshNotHolder(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	want(t, f.call(f.loaded(), "two", "refresh", `{"handle":"`+f.handle+`"}`), `"reason":"not_holder"`)
	want(t, f.call(f.loaded(), "one", "refresh", `{"handle":"`+f.handle+`","base":"main"}`), `"outcome":"invalid_request"`)
}

// A push can be refused by another ref before the workspace moves.
func TestRefreshShadowed(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("n.txt", "new\n")
	f.git("-C", "owner/name.git", "update-ref", "refs/tags/refs/heads/"+f.handle, f.base)
	f.unmoved(func() { f.refresh(`"outcome":"refused"`, "another ref of the remote") })
}

// A merge that a killed process left in the record is finished first.
func TestRefreshResumes(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	target := f.advance("n.txt", "new\n")
	// The files are moved already, HEAD is not.
	f.git("-C", f.dir, "fetch", "--quiet", f.url+"/owner/name.git", "main")
	f.git("-C", f.dir, "read-tree", "-m", "-u", f.base, target)
	f.fixture.edit(f.handle, func(r map[string]any) {
		r["merge"] = map[string]any{"head": f.base, "commit": target, "base": target}
	})
	f.refresh(`"outcome":"ok"`, `"state":"updated"`, `"head":"`+target+`"`)
	if f.head() != target || f.content("n.txt") != "new\n" {
		t.Error(f.head())
	}
}

func TestRefreshBranchMovesBeforePush(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	f.stop("committed", f.request())
	var tip string
	f.hooks.publishStep = func(name string) {
		if name == "merged" {
			tip = f.moveBranch(f.base)
		}
	}
	f.refresh(`"outcome":"refused"`, `"reason":"backend_unavailable"`)
	if f.remote() != tip || !strings.Contains(f.log.String(), "call refresh again") {
		t.Error(f.remote(), f.log.String())
	}
}

// After the workspace has moved, a push that did not happen is uncertain.
func TestRefreshBranchMovesAfterMerge(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("n.txt", "new\n")
	f.hooks.publishStep = func(name string) {
		if name == "merged" {
			f.moveBranch(f.base)
		}
	}
	f.refresh(`"outcome":"uncertain"`, `"state":"updated"`)
}

func TestRefreshNeedsWriteToken(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("n.txt", "new\n")
	f.configuration = strings.Replace(f.configuration, "write_token = ", "# ", 1)
	f.unmoved(func() { f.refresh(`"outcome":"refused"`) })
	if !strings.Contains(f.log.String(), "forge.write_token") {
		t.Error(f.log.String())
	}
}

// The backend refuses it also if a client got the tool from an earlier file.
func TestRefreshNeedsScanChoice(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("n.txt", "new\n")
	f.configuration = strings.Replace(f.configuration, "secret_scan = \"scan\"\n", "", 1)
	f.unmoved(func() { f.refresh(`"reason":"backend_unavailable"`, "has no secret_scan") })
}

func TestRefreshReplies(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]contract.Response{
		workspace.ErrMergeUnresolved: {Outcome: contract.Refused, Reason: contract.Unresolved},
		errors.New("disk"):           {Outcome: contract.Uncertain},
	} {
		if got := notMoved(err); got.Outcome != want.Outcome || got.Reason != want.Reason {
			t.Error(err, got)
		}
	}
	p := &publisher{repository: config.Repository{Alias: "sample"}}
	long := strings.Repeat("p", maxPathBytes-1)
	data := p.refreshed(contract.OK, contract.RefreshConflicted, "", []string{long, "q", "r"}).Data.(contract.Refreshed)
	if len(data.Paths) != 2 || !data.Truncated {
		t.Error(len(data.Paths), data.Truncated)
	}
	// A name that no reply can carry is never a conflict with a partial list.
	for _, bad := range []string{"b\xff", "b\u200B"} {
		blocked := &workspace.InTheWayError{Files: []workspace.Obstacle{{Path: "a", Tracked: true}, {Path: bad}}}
		if got := p.inTheWay("", blocked); got.Reason != contract.LocalChanges {
			t.Errorf("%q: %+v", bad, got)
		}
	}
}
