//go:build linux || darwin

package backend

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/store"
)

func (f *publishing) resolve(step string, parts ...string) string {
	f.t.Helper()
	got := call(f.t, f.loaded(), "one", "resolve", `{"handle":"`+f.handle+`","step":"`+step+`"}`)
	if strings.Contains(got, writeMarker) || strings.Contains(got, f.root) {
		f.t.Error("the reply shows too much:", got)
	}
	want(f.t, got, parts...)
	return got
}

// conflicting is a published workspace whose file the target branch has too.
func conflicting(t *testing.T) (*publishing, string) {
	t.Helper()
	f := publishedOnce(t)
	return f, f.advance("a.txt", "theirs\n")
}

func TestRefreshHoldsConflict(t *testing.T) {
	f, target := conflicting(t)
	head, remote := f.head(), f.remote()
	held := []string{`"outcome":"ok"`, `"state":"resolving"`, `"paths":["a.txt"]`, `"base":"` + target + `"`, `"head":"` + head + `"`}
	f.refresh(held...)
	if f.head() != head || f.remote() != remote || f.pushes != 1 || !strings.Contains(f.content("a.txt"), "<<<<<<<") {
		t.Error(f.head(), f.remote(), f.pushes, f.content("a.txt"))
	}
	want(t, f.lanes(), `"unresolved":true`, `"base":"`+f.base+`"`)
	want(t, call(t, f.loaded(), "one", "claim", `{"handle":"`+f.handle+`"}`), `"unresolved":true`)
	r := contract.PublishRequest{Handle: f.handle, Base: f.base, ExpectedTip: remote, Snapshot: f.snapshot(remote),
		Paths: []string{"a.txt"}, Title: "Add a file"}
	want(t, f.publish("one", r), `"outcome":"refused"`, `"reason":"unresolved"`, heldText)
	// A repeat returns the merge and keeps the edits.
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.refresh(held...)
	if f.content("a.txt") != "both\n" {
		t.Error(f.content("a.txt"))
	}

	// pr-guard cannot move the merge to a newer target.
	f.advance("n.txt", "new\n")
	f.unmoved(func() {
		f.refresh(`"outcome":"refused"`, `"reason":"requirements_not_met"`, "abort, then refresh again")
	})

	f.resolve("abort", `"outcome":"ok"`, `"state":"aborted"`, `"base":"`+target+`"`, `"head":"`+head+`"`, `"repository":"sample"`)
	if f.head() != head || f.content("a.txt") != "content\n" || f.out("-C", f.dir, "status", "--porcelain") != "" {
		t.Error(f.head(), f.content("a.txt"))
	}
	want(t, f.lanes(), `"unresolved":false`, `"base":"`+f.base+`"`)
	f.resolve("abort", `"reason":"requirements_not_met"`, "No merge is held")
}

// The branch can have a new pull request since the last publication.
func TestRefreshHoldsForNewPull(t *testing.T) {
	f, _ := conflicting(t)
	f.pulls[0].closed = true
	f.pulls = append(f.pulls, fakePull{branch: f.handle, head: f.remote()})
	f.refresh(`"state":"resolving"`)
	want(t, f.lanes(), `"pull_request":2`, `"head":"`+f.remote()+`"`)
}

// Work that is staged after a stopped abort stays.
func TestStagedAfterStoppedAbort(t *testing.T) {
	f, _ := conflicting(t)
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
	f, _ := conflicting(t)
	f.resolve("abort", `"reason":"requirements_not_met"`, "No merge is held")
	f.refresh(`"state":"resolving"`)
	want(t, call(t, f.loaded(), "two", "resolve", `{"handle":"`+f.handle+`","step":"abort"}`), `"reason":"not_holder"`)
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
	lock, err := records.Lock(f.handle)
	if err != nil {
		f.t.Fatal(err)
	}
	defer lock.Close()
	if err := lock.Write(1, after); err != nil {
		f.t.Fatal(err)
	}
}

// A refresh does not answer with a merge that is no longer in the files.
func TestRefreshAfterStoppedAbort(t *testing.T) {
	f, _ := conflicting(t)
	f.refresh(`"state":"resolving"`)
	f.stopAbort()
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
	f, _ := conflicting(t)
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
	f := newPublishing(t)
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
	f, _ := conflicting(t)
	f.interrupt("held", func() { f.refresh() })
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
