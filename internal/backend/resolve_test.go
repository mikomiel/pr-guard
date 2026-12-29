//go:build linux || darwin

package backend

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/store"
)

func (f *publishing) resolve(step string, parts ...string) string {
	f.t.Helper()
	got := f.call(f.loaded(), "one", "resolve", `{"handle":"`+f.handle+`","step":"`+step+`"}`)
	if strings.Contains(got, writeMarker) || strings.Contains(got, f.root) {
		f.t.Error("the reply shows too much:", got)
	}
	want(f.t, got, parts...)
	return got
}

func publishedOnceParallel(t *testing.T) *publishing {
	t.Helper()
	f := newParallelPublishing(t)
	f.published(f.publish("one", f.request()))
	return f
}

// conflicting is a published workspace whose file the target branch has too.
func conflicting(t *testing.T) (*publishing, string) {
	t.Helper()
	f := publishedOnce(t)
	return f, f.advance("a.txt", "theirs\n")
}

func conflictingParallel(t *testing.T) (*publishing, string) {
	t.Helper()
	f := publishedOnceParallel(t)
	return f, f.advance("a.txt", "theirs\n")
}

func TestRefreshHoldsConflict(t *testing.T) {
	t.Parallel()
	f, target := conflictingParallel(t)
	head, remote := f.head(), f.remote()
	held := []string{`"outcome":"ok"`, `"state":"resolving"`, `"paths":["a.txt"]`, `"base":"` + target + `"`, `"head":"` + head + `"`}
	f.refresh(held...)
	if f.head() != head || f.remote() != remote || f.pushes != 1 || !strings.Contains(f.content("a.txt"), "<<<<<<<") {
		t.Error(f.head(), f.remote(), f.pushes, f.content("a.txt"))
	}
	want(t, f.lanes(), `"unresolved":true`, `"base":"`+f.base+`"`)
	want(t, f.call(f.loaded(), "one", "claim", `{"handle":"`+f.handle+`"}`), `"unresolved":true`)
	r := contract.PublishRequest{Handle: f.handle, Base: f.base, ExpectedTip: remote, Snapshot: f.snapshot(remote),
		Paths: []string{"a.txt"}, Title: "Add a file"}
	want(t, f.publish("one", r), `"outcome":"refused"`, `"reason":"unresolved"`, heldText)
	// A repeat returns the merge and keeps the edits.
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.refresh(held...)
	if f.content("a.txt") != "both\n" {
		t.Error(f.content("a.txt"))
	}

	// Moving the target returns the edited file to conflict and saves the old edit.
	target = f.advance("a.txt", "theirs again\n")
	f.refresh(`"outcome":"ok"`, `"state":"resolving"`, `"paths":["a.txt"]`, `"base":"`+target+`"`)
	if f.content("a.txt") == "both\n" || !strings.Contains(f.content("a.txt"), "theirs again\n") {
		t.Error(f.content("a.txt"))
	}

	f.resolve("abort", `"outcome":"ok"`, `"state":"aborted"`, `"base":"`+target+`"`, `"head":"`+head+`"`, `"repository":"sample"`)
	if f.head() != head || f.content("a.txt") != "content\n" || f.out("-C", f.dir, "status", "--porcelain") != "" {
		t.Error(f.head(), f.content("a.txt"))
	}
	want(t, f.lanes(), `"unresolved":false`, `"base":"`+f.base+`"`)
	f.resolve("abort", `"reason":"requirements_not_met"`, "No merge is held")
}

// The branch can have a new pull request since the last publication.
func TestRefreshHoldsForNewPull(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.pulls[0].closed = true
	f.pulls = append(f.pulls, fakePull{branch: f.handle, head: f.remote()})
	f.refresh(`"state":"resolving"`)
	want(t, f.lanes(), `"pull_request":2`, `"head":"`+f.remote()+`"`)
}

// Work that is staged after a stopped abort stays.
func TestStagedAfterStoppedAbort(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	f.stopAbort()
	f.put(filepath.Join(f.dir, "a.txt"), "new work\n")
	f.git("-C", f.dir, "add", "a.txt")
	f.unmoved(func() {
		f.refresh(`"outcome":"refused"`, `"reason":"local_changes"`, "a.txt")
		f.resolve("abort", `"outcome":"refused"`, `"reason":"local_changes"`, "a.txt")
	})
	if f.content("a.txt") != "new work\n" || f.out("-C", f.dir, "show", ":a.txt") != "new work" {
		t.Error("the new work is gone", f.content("a.txt"))
	}
}

func TestResolveRefused(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.resolve("abort", `"reason":"requirements_not_met"`, "No merge is held")
	f.refresh(`"state":"resolving"`)
	want(t, f.call(f.loaded(), "two", "resolve", `{"handle":"`+f.handle+`","step":"abort"}`), `"reason":"not_holder"`)
	f.put(filepath.Join(f.dir, "mine"), "x\n")
	f.resolve("abort", `"outcome":"refused"`, `"reason":"local_changes"`, "mine")
	if f.content("mine") != "x\n" {
		t.Error("lost")
	}
	if err := os.Remove(filepath.Join(f.dir, "mine")); err != nil {
		t.Fatal(err)
	}
	f.resolve("abort", `"state":"aborted"`)
}

// A held merge stops every write but resolve, and each answer names it. The next
// step is not one of these writes.
func TestHeldMergeNextStep(t *testing.T) {
	f := newHolding(t)
	want(t, f.state(), `"next_step":"ask_maintainer"`)
	f.advance("a.txt", "theirs\n")
	f.refresh(`"state":"resolving"`)
	for _, conflict := range []bool{false, true} {
		f.conflict = conflict
		want(t, f.state(), `"next_step":"refresh"`)
	}
	f.conflict = false
	want(t, f.hold(""), `"unresolved"`, heldText)
	want(t, f.release("1"), `"unresolved"`, heldText)
	f.stays(f.retire("one"), `"unresolved"`, heldText)
	f.stays(f.discard(f.confirmed()), `"unresolved"`, heldText, "discard of retire does not end it")

	// The same way out exists after the pull request has closed.
	f.pulls[0].closed = true
	f.stays(f.retire("one"), `"unresolved"`, heldText)
	f.resolve("abort", `"state":"aborted"`)
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
}

// stopAbort leaves the workspace as an abort that was stopped after it had
// restored the files.
func (f *publishing) stopAbort() {
	f.t.Helper()
	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		f.t.Fatal(err)
	}
	defer records.Close()
	var before, after map[string]any
	if err := records.Read(f.handle, 1, &before); err != nil {
		f.t.Fatal(err)
	}
	f.resolve("abort", `"state":"aborted"`)
	if err := records.Read(f.handle, 1, &after); err != nil {
		f.t.Fatal(err)
	}
	merge := before["merge"].(map[string]any)
	merge["aborting"] = true
	after["merge"] = merge
	lock := mustLock(f.t, records, f.handle)
	defer lock.Close()
	if err := lock.Write(1, after); err != nil {
		f.t.Fatal(err)
	}
}

// A refresh does not answer with a merge that is no longer in the files.
func TestRefreshAfterStoppedAbort(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	f.stopAbort()
	f.unmoved(func() { f.complete(nil, `"outcome":"refused"`, "call refresh") })
	target := f.advance("n.txt", "new\n")
	restored := f.content("a.txt")
	f.put(filepath.Join(f.dir, "a.txt"), "new work\n")
	f.unmoved(func() { f.refresh(`"outcome":"refused"`, `"reason":"local_changes"`, "a.txt") })
	if f.content("a.txt") != "new work\n" {
		t.Error("the new work is gone")
	}
	f.put(filepath.Join(f.dir, "a.txt"), restored)
	f.refresh(`"outcome":"ok"`, `"state":"resolving"`, `"base":"`+target+`"`)
	if !strings.Contains(f.content("a.txt"), "<<<<<<<") || f.content("n.txt") != "new\n" {
		t.Error(f.content("a.txt"), f.content("n.txt"))
	}
}

// The commits that only the remote branch has are taken over before the merge
// is held.
func TestRefreshHoldsAfterRemoteCommits(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	tip := f.moveBranch(f.remote())
	f.refresh(`"state":"resolving"`, `"head":"`+tip+`"`)
	if f.head() != tip {
		t.Error(f.head())
	}
	want(t, f.lanes(), `"unresolved":true`)
	f.resolve("abort", `"state":"aborted"`, `"head":"`+tip+`"`)
	if f.head() != tip {
		t.Error(f.head())
	}
	want(t, f.publish("one", finishing(f.request())), `"outcome":"refused"`)
}

// A file that Git ignores stops the hold and stays.
func TestRefreshHoldInTheWay(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.put(filepath.Join(f.dir, ".gitignore"), "b.txt\n")
	r := f.request()
	r.Paths = []string{".gitignore", "a.txt"}
	f.published(f.publish("one", r))
	f.advance("b.txt", "theirs\n")
	f.advance("a.txt", "theirs\n")
	f.put(filepath.Join(f.dir, "b.txt"), "mine\n")
	f.unmoved(func() { f.refresh(`"outcome":"refused"`, `"reason":"local_changes"`, "b.txt") })
	if f.content("b.txt") != "mine\n" || f.content("a.txt") != "content\n" {
		t.Error("changed")
	}
	want(t, f.lanes(), `"unresolved":false`)
}

// A repeat finishes a hold that was stopped, and returns a held merge.
func TestRefreshHoldStopped(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.interrupt("held", func() { f.call(f.loaded(), "one", "refresh", `{"handle":"`+f.handle+`"}`) })
	f.refresh(`"outcome":"ok"`, `"state":"resolving"`, `"paths":["a.txt"]`)
	f.resolve("abort", `"state":"aborted"`)
}

// A closed pull request refuses a refresh, but the recorded merge still ends:
// refresh finishes an interrupted hold, and abort works.
func TestRefreshHoldClosed(t *testing.T) {
	for name, stopped := range map[string]bool{"held": false, "stopped hold": true} {
		t.Run(name, func(t *testing.T) {
			f, _ := conflicting(t)
			if stopped {
				restore := f.stopGit("update-index -z")
				f.refresh(`"outcome":"uncertain"`)
				restore()
			} else {
				f.refresh(`"state":"resolving"`)
			}
			f.pulls[0].closed = true
			f.refresh(`"reason":"pull_request_closed"`)
			if merge := f.record()["merge"].(map[string]any); merge["held"] != true {
				t.Error("not held:", merge)
			}
			f.resolve("abort", `"state":"aborted"`)
			if f.record()["merge"] != nil || f.content("a.txt") != "content\n" {
				t.Error("the merge is still recorded")
			}
		})
	}
}

// complete calls resolve and keeps the named files.
func (f *publishing) complete(keep []string, parts ...string) string {
	f.t.Helper()
	raw, err := json.Marshal(map[string]any{"handle": f.handle, "step": contract.StepComplete, "keep": append([]string{}, keep...)})
	if err != nil {
		f.t.Fatal(err)
	}
	got := f.call(f.loaded(), "one", "resolve", string(raw))
	if strings.Contains(got, writeMarker) || strings.Contains(got, f.root) {
		f.t.Error("the reply shows too much:", got)
	}
	want(f.t, got, parts...)
	return got
}

func TestResolveComplete(t *testing.T) {
	t.Parallel()
	f, target := conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	head := f.head()
	stopped := func(parts ...string) {
		t.Helper()
		f.unmoved(func() { f.complete(nil, parts...) })
		want(t, f.lanes(), `"unresolved":true`)
	}
	// The file is as the hold has left it, with markers.
	stopped(`"reason":"requirements_not_met"`, "conflict markers are left")
	f.put(filepath.Join(f.dir, "mine"), "x\n")
	stopped(`"reason":"local_changes"`, "mine")
	if err := os.Remove(filepath.Join(f.dir, "mine")); err != nil {
		t.Fatal(err)
	}
	f.put(filepath.Join(f.dir, "a.txt"), "forbidden\n")
	stopped(`"reason":"requirements_not_met"`, "a rule")
	f.put(filepath.Join(f.dir, "a.txt"), "secret\n")
	stopped(`"reason":"requirements_not_met"`)
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.unmoved(func() { f.complete([]string{"n.txt"}, "keep names a file that is not in conflict") })

	got := f.complete(nil, `"outcome":"ok"`, `"state":"updated"`, `"base":"`+target+`"`, `"repository":"sample"`)
	merged := f.head()
	want(t, got, `"head":"`+merged+`"`)
	if parents := f.out("-C", f.dir, "show", "--no-patch", "--format=%P", merged); parents != head+" "+target {
		t.Error("parents:", parents)
	}
	if f.remote() != merged || f.pushes != 2 || f.content("a.txt") != "both\n" ||
		f.out("-C", f.dir, "status", "--porcelain") != "" {
		t.Error(f.remote(), f.pushes, f.content("a.txt"))
	}
	want(t, f.lanes(), `"unresolved":false`, `"base":"`+target+`"`)
	f.complete(nil, `"reason":"requirements_not_met"`, "No merge is held")
	f.refresh(`"state":"current"`)
}

// Both sides add an underline of seven "=": a resolution has one more of them
// than each side, and a separator that is left is still one too many.
func TestResolveHeadings(t *testing.T) {
	t.Parallel()
	const one, mine, theirs = "v1\n=======\n", "v2\n=======\n", "v3\n=======\n"
	f := publishedOnceParallel(t)
	f.advance("n.rst", one)
	f.refresh(`"state":"updated"`)
	f.put(filepath.Join(f.dir, "n.rst"), one+mine)
	r := f.request()
	r.Paths = []string{"n.rst"}
	want(t, f.publish("one", r), `"outcome":"ok"`)
	f.advance("n.rst", one+theirs)
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "n.rst"), one+mine+"=======\n"+theirs)
	f.unmoved(func() { f.complete(nil, "conflict markers are left") })
	f.put(filepath.Join(f.dir, "n.rst"), one+mine+theirs)
	f.complete(nil, `"outcome":"ok"`)

	// Git takes a heading that both sides add alike only once, so the separator
	// that is left is one too many also here.
	f = publishedOnceParallel(t)
	f.advance("n.rst", "end\n")
	f.refresh(`"state":"updated"`)
	f.put(filepath.Join(f.dir, "n.rst"), mine+"text\nours\n")
	r = f.request()
	r.Paths = []string{"n.rst"}
	want(t, f.publish("one", r), `"outcome":"ok"`)
	f.advance("n.rst", mine+"text\ntheirs\n")
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "n.rst"), mine+"text\nours\n=======\ntheirs\n")
	f.unmoved(func() { f.complete(nil, "conflict markers are left") })
	f.put(filepath.Join(f.dir, "n.rst"), mine+"text\nours\ntheirs\n")
	f.complete(nil, `"outcome":"ok"`)
}

// A stopped completion ends also after the pull request has closed. Until then
// nothing gives it up, and after it retire needs discard.
func TestRefreshCompletionClosed(t *testing.T) {
	f, _ := conflicting(t)
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	restore := f.stopGit("update-ref HEAD")
	f.complete(nil, `"outcome":"uncertain"`)
	restore()
	f.pulls[0].closed = true
	snapshot := f.confirmed()
	f.stays(f.retire("one"), `"unresolved"`, "Only refresh ends it")
	f.stays(f.discard(snapshot), `"unresolved"`, "Only refresh ends it")
	f.stays(f.resolve("abort"), "call refresh")
	f.refresh(`"reason":"pull_request_closed"`)
	if f.record()["merge"] != nil || f.out("-C", f.dir, "status", "--porcelain") != "" {
		t.Error("the merge is still recorded")
	}
	f.stays(f.retire("one"), `"unresolved"`, "Call refresh again. If the pull request has closed, give the work up by retire with discard.")
	want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`)
}

// Two files with markers are compared with the same files of the parents, and
// each of those is read once.
func TestResolveReadsOnce(t *testing.T) {
	f, _ := conflicting(t)
	f.advance("n.txt", "new\n")
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "n.txt"), f.content("a.txt"))
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	f.put(filepath.Join(dir, "git"), "#!/bin/sh\ncase \"$*\" in *' cat-file blob '*) echo \"$*\" >>'"+log+"';; esac\n"+
		"exec '"+bin+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(dir, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.unmoved(func() { f.complete(nil, "conflict markers are left") })
	read, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(read)), "\n")
	slices.Sort(lines)
	if len(slices.Compact(slices.Clone(lines))) != len(lines) {
		t.Error(lines)
	}
}

// A file of the target that nobody has changed is taken as it is, also above the
// size limit of a publication. An edited one is read.
func TestResolveCleanFiles(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.advance("big.bin", strings.Repeat("\x00", 100<<20+1))
	f.advance("n.txt", "new\n")
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.put(filepath.Join(f.dir, "n.txt"), "edited\n")
	f.complete(nil, `"outcome":"ok"`)
	if got := f.out("-C", f.dir, "show", "HEAD:n.txt"); got != "edited" {
		t.Error(got)
	}
	if got := f.out("-C", f.dir, "cat-file", "-s", "HEAD:big.bin"); got != "104857601" {
		t.Error(got)
	}
}

// A conflict that is right as it is needs keep.
func TestResolveKeep(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("a.bin", "base\x00")
	f.refresh(`"state":"updated"`)
	f.put(filepath.Join(f.dir, "a.bin"), "ours\x00")
	r := f.request()
	r.Paths = []string{"a.bin"}
	want(t, f.publish("one", r), `"outcome":"ok"`)
	f.advance("a.bin", "theirs\x00")
	f.refresh(`"state":"resolving"`, `"paths":["a.bin"]`)
	f.unmoved(func() { f.complete(nil, "in conflict and unchanged") })
	f.complete([]string{"a.bin"}, `"outcome":"ok"`, `"state":"updated"`)
	if f.content("a.bin") != "ours\x00" || f.remote() != f.head() {
		t.Error(f.content("a.bin"))
	}
}

// A deletion decides a conflict.
func TestResolveDeletion(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	if err := os.Remove(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.complete(nil, `"outcome":"ok"`)
	if f.out("-C", f.dir, "ls-files", "a.txt") != "" || f.out("-C", f.dir, "status", "--porcelain") != "" {
		t.Error(f.out("-C", f.dir, "status", "--porcelain"))
	}
}

// Git makes the name of a file that has a directory in its place, and no commit
// takes that name.
func TestResolveMadeName(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("d", "base\n")
	f.refresh(`"state":"updated"`)
	f.put(filepath.Join(f.dir, "d"), "ours\n")
	r := f.request()
	r.Paths = []string{"d"}
	want(t, f.publish("one", r), `"outcome":"ok"`)
	head := f.head()
	f.git("-C", "seed", "rm", "--quiet", "d")
	if err := os.MkdirAll(filepath.Join(f.root, "seed", "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.advance("d/below", "theirs\n")
	f.refresh(`"state":"resolving"`)
	made := "d~" + head
	for _, keep := range [][]string{nil, {made}} {
		f.complete(keep, `"reason":"requirements_not_met"`, "Git made the name")
	}
	if err := os.Remove(filepath.Join(f.dir, made)); err != nil {
		t.Fatal(err)
	}
	f.complete(nil, `"outcome":"ok"`)
	if f.content("d/below") != "theirs\n" || f.out("-C", f.dir, "ls-files", "d", made) != "d/below" {
		t.Error(f.out("-C", f.dir, "ls-files"))
	}
}

// A resolution goes to a new tip that has not changed the file. A half one is
// still no resolution there. Nothing private is pushed.
func TestResolveTargetMoved(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.advance("n.txt", "new\n")
	f.unmoved(func() { f.complete(nil, `"reason":"stale_revision"`) })
	f.refresh(`"state":"resolving"`, `"paths":["a.txt"]`)
	if f.content("a.txt") != "both\n" || f.content("n.txt") != "new\n" {
		t.Error(f.content("a.txt"), f.content("n.txt"))
	}
	f.complete(nil, `"outcome":"ok"`, `"state":"updated"`)
	if refs := f.out("-C", "owner/name.git", "for-each-ref", "refs/pr-guard"); refs != "" || f.content("a.txt") != "both\n" {
		t.Error("pushed", refs, f.content("a.txt"))
	}

	f, _ = conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "<<<<<<< a\nhalf\n")
	f.advance("n.txt", "new\n")
	f.refresh(`"state":"resolving"`)
	f.unmoved(func() { f.complete(nil, `"reason":"requirements_not_met"`, "conflict markers are left") })
	f.advance("a.txt", "theirs again\n")
	f.refresh(`"state":"resolving"`, `"paths":["a.txt"]`)
	if f.content("a.txt") == "<<<<<<< a\nhalf\n" || !strings.Contains(f.content("a.txt"), "theirs again\n") {
		t.Error(f.content("a.txt"))
	}
	f.unmoved(func() { f.complete(nil, `"reason":"requirements_not_met"`, "conflict markers are left") })
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.advance("a.txt", "content\n")
	f.refresh(`"state":"resolving"`, `"paths":["a.txt"]`)
	if f.content("a.txt") != "content\n" {
		t.Error(f.content("a.txt"))
	}
	f.unmoved(func() { f.complete(nil, `"reason":"requirements_not_met"`, "in conflict and unchanged") })
	f.complete([]string{"a.txt"}, `"outcome":"ok"`, `"state":"updated"`)
	if refs := f.out("-C", "owner/name.git", "for-each-ref", "refs/pr-guard"); refs != "" {
		t.Error("pushed", refs)
	}
	clone := filepath.Join(f.state, "clones", "sample.git")
	resRefs := strings.Fields(f.out("-C", clone, "for-each-ref", "--format=%(refname)", "refs/pr-guard/resolution/"+f.handle))
	if len(resRefs) != 3 {
		t.Errorf("resolution refs %v", resRefs)
	}

	// Mixed move: one edited file stays carried while the changed one returns.
	f = publishedOnceParallel(t)
	f.put(filepath.Join(f.dir, "b.txt"), "ours\n")
	r := f.request()
	r.Paths = []string{"b.txt"}
	want(t, f.publish("one", r), `"outcome":"ok"`)
	f.advance("a.txt", "theirs\n")
	f.advance("b.txt", "theirs\n")
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "a mine\n")
	f.put(filepath.Join(f.dir, "b.txt"), "b mine\n")
	f.advance("a.txt", "theirs 2\n")
	f.refresh(`"state":"resolving"`, `"paths":["a.txt","b.txt"]`)
	if f.content("b.txt") != "b mine\n" || !strings.Contains(f.content("a.txt"), "theirs 2\n") {
		t.Error(f.content("a.txt"), f.content("b.txt"))
	}
	f.unmoved(func() { f.complete(nil, `"reason":"requirements_not_met"`, "conflict markers are left") })
	f.put(filepath.Join(f.dir, "a.txt"), "a resolved\n")
	f.complete(nil, `"outcome":"ok"`, `"state":"updated"`)
	if f.content("a.txt") != "a resolved\n" || f.content("b.txt") != "b mine\n" {
		t.Error(f.content("a.txt"), f.content("b.txt"))
	}
}

func TestResolveRemoteMoved(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.moveBranch(f.remote())
	f.unmoved(func() { f.complete(nil, `"reason":"requirements_not_met"`, "remote branch has commits") })
}

// When the workspace record has no publication entry, settle does not fetch the
// PR branch; overtaken must fetch s.tip itself so it returns
// requirements_not_met instead of backend_unavailable.
func TestResolveOvertakenFetchesWithoutRecord(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	var rec map[string]any
	if err := records.Read(f.handle, 1, &rec); err != nil {
		t.Fatal(err)
	}
	delete(rec, "publication")
	lock := mustLock(t, records, f.handle)
	if err := lock.Write(1, rec); err != nil {
		lock.Close()
		t.Fatal(err)
	}
	lock.Close()
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.moveBranch(f.remote())
	f.unmoved(func() {
		f.complete(nil, `"outcome":"refused"`, `"reason":"requirements_not_met"`, "remote branch has commits")
	})
}

// After a stop and after a lost push, refresh finishes what was begun.
func TestResolveStopped(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"merged", "pushed", "push lost"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			f, _ := conflictingParallel(t)
			f.refresh(`"state":"resolving"`)
			f.put(filepath.Join(f.dir, "a.txt"), "both\n")
			if step == "push lost" {
				f.refusePush = true
				f.complete(nil, `"outcome":"uncertain"`, `"state":"updated"`)
				f.refusePush = false
			} else {
				f.interrupt(step, func() { f.complete(nil) })
			}
			merged := f.head()
			f.refresh(`"outcome":"ok"`)
			if f.head() != merged || f.remote() != merged || f.pushes != 2 {
				t.Error(f.head(), f.remote(), f.pushes)
			}
		})
	}
}

// Where the workspace puts its file back over the directory of the target,
// there is no file below it.
func TestResolveFileOverDirectory(t *testing.T) {
	t.Parallel()
	f := publishedOnceParallel(t)
	f.advance("d", "base\n")
	f.refresh(`"state":"updated"`)
	f.put(filepath.Join(f.dir, "d"), "ours\n")
	r := f.request()
	r.Paths = []string{"d"}
	want(t, f.publish("one", r), `"outcome":"ok"`)
	head := f.head()
	f.git("-C", "seed", "rm", "--quiet", "d")
	if err := os.MkdirAll(filepath.Join(f.root, "seed", "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.advance("d/below", "theirs\n")
	f.refresh(`"state":"resolving"`)
	for _, name := range []string{"d~" + head, "d/below", "d"} {
		if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	f.put(filepath.Join(f.dir, "d"), "ours\n")
	f.complete(nil, `"outcome":"ok"`)
	if got := f.out("-C", f.dir, "ls-files", "d", "d~"+head); got != "d" || f.content("d") != "ours\n" {
		t.Error(got)
	}
}

// The target brings a file where the workspace has a directory. Either can stay.
func TestResolveDirectoryOverFile(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]bool{"file": true, "directory": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := publishedOnceParallel(t)
			if err := os.Mkdir(filepath.Join(f.dir, "d"), 0o700); err != nil {
				t.Fatal(err)
			}
			f.put(filepath.Join(f.dir, "d", "below"), "ours\n")
			r := f.request()
			r.Paths = []string{"d/below"}
			want(t, f.publish("one", r), `"outcome":"ok"`)
			f.advance("d", "theirs\n")
			f.refresh(`"state":"resolving"`)
			made := "d~" + f.out("-C", "seed", "rev-parse", "HEAD")
			f.complete([]string{made}, `"reason":"requirements_not_met"`, "Git made the name")
			if err := os.Remove(filepath.Join(f.dir, made)); err != nil {
				t.Fatal(err)
			}
			kept, content := "d/below", "ours\n"
			if file {
				if err := os.RemoveAll(filepath.Join(f.dir, "d")); err != nil {
					t.Fatal(err)
				}
				kept, content = "d", "theirs\n"
				f.put(filepath.Join(f.dir, "d"), content)
				f.put(filepath.Join(f.dir, "other"), "x\n")
				f.complete(nil, `"reason":"local_changes"`)
				if err := os.Remove(filepath.Join(f.dir, "other")); err != nil {
					t.Fatal(err)
				}
			}
			f.complete(nil, `"outcome":"ok"`)
			if got := f.out("-C", f.dir, "ls-files", "d", made); got != kept || f.content(kept) != content {
				t.Error(got)
			}
			if got := f.out("-C", f.dir, "status", "--porcelain"); got != "" {
				t.Error(got)
			}
		})
	}
}

// A held merge without edits goes to the new tip, and complete then has that tip
// as a parent. What stops the move changes nothing.
func TestRefreshMovesHeld(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	head := f.head()
	target := f.advance("n.txt", "new\n")
	f.put(filepath.Join(f.dir, "n.txt"), "mine\n")
	f.unmoved(func() { f.refresh(`"outcome":"refused"`, `"reason":"local_changes"`, "n.txt") })
	f.git("-C", f.dir, "clean", "--quiet", "--force")
	f.refresh(`"outcome":"ok"`, `"state":"resolving"`, `"paths":["a.txt"]`, `"base":"`+target+`"`, `"head":"`+head+`"`)
	if f.content("n.txt") != "new\n" || !strings.Contains(f.content("a.txt"), ">>>>>>> "+target) {
		t.Error(f.content("n.txt"), f.content("a.txt"))
	}
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.complete(nil, `"outcome":"ok"`, `"state":"updated"`, `"base":"`+target+`"`)
	if parents := f.out("-C", f.dir, "show", "--no-patch", "--format=%P", "HEAD"); parents != head+" "+target {
		t.Error("parents:", parents)
	}

	f, _ = conflictingParallel(t)
	f.refresh(`"state":"resolving"`)
	f.advance("n.txt", "new\n")
	f.moveBranch(f.remote())
	f.unmoved(func() { f.refresh(`"reason":"requirements_not_met"`, "remote branch has commits") })
}

// Only refresh ends a stopped move, also after the pull request has closed.
func TestRefreshStoppedMove(t *testing.T) {
	f, _ := conflicting(t)
	f.refresh(`"state":"resolving"`)
	f.advance("n.txt", "new\n")
	restore := f.stopGit("read-tree -m")
	f.refresh(`"outcome":"uncertain"`)
	restore()
	f.unmoved(func() {
		f.complete(nil, `"outcome":"refused"`, "call refresh")
		f.resolve("abort", `"outcome":"refused"`, "call refresh")
	})
	want(t, call(t, f.loaded(), "one", "claim", `{"handle":"`+f.handle+`"}`), `"unresolved":true`)
	f.stays(f.discard(f.confirmed()), `"unresolved"`, "Only refresh ends it")
	f.pulls[0].closed = true
	f.refresh(`"reason":"pull_request_closed"`)
	if merge := f.record()["merge"].(map[string]any); merge["next"] != nil || f.content("n.txt") != "new\n" {
		t.Error("the move has not ended:", merge)
	}
	f.resolve("abort", `"state":"aborted"`)
}

// A submodule that the merge brings is committed as the target has it.
func TestResolveSubmodule(t *testing.T) {
	t.Parallel()
	f, _ := conflictingParallel(t)
	id := f.out("-C", "seed", "rev-parse", "HEAD")
	f.git("-C", "seed", "update-index", "--add", "--cacheinfo", "160000,"+id+",sub")
	f.git("-C", "seed", "commit", "--quiet", "-m", "submodule")
	f.git("-C", "seed", "push", "--quiet", "../owner/name.git", "main")
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.complete(nil, `"outcome":"ok"`)
	if got := f.out("-C", f.dir, "ls-files", "--stage", "sub"); !strings.HasPrefix(got, "160000 "+id) {
		t.Error(got)
	}
}
