//go:build linux || darwin

package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

// lane is a new workspace and its view.
func lane(t *testing.T) (*createFixture, *View, string) {
	t.Helper()
	f := newCreate(t)
	handle, err := f.create(t.Context(), "")
	f.do(err)
	view, err := Look(f.setup.StateDir, f.setup.WorkspaceDir, f.setup.Principal, handle)
	f.do(err)
	return f, view, filepath.Join(f.setup.WorkspaceDir, handle)
}

// A directory that is swapped while Take reads it gives no report.
func TestPreviewMovedWhileRead(t *testing.T) {
	f, view, dir := lane(t)
	reads, files := 0, len(strings.Fields(f.output(dir, "ls-files")))
	defer func() { afterRead = func(string) {} }()
	afterRead = func(string) {
		// The last file of the second pass of Take.
		if reads++; reads == 2*files {
			f.do(os.Rename(dir, dir+"-old"))
			f.do(os.Mkdir(dir, 0o700))
		}
	}
	if _, err := view.Report(t.Context(), f.git, "", nil); err != errMoved || reads != 2*files {
		t.Error(reads, err)
	}
}

// Git does not run in a directory that is no longer the worktree.
func TestPreviewMovedBeforeRead(t *testing.T) {
	f, view, dir := lane(t)
	f.do(os.Rename(dir, dir+"-old"))
	f.do(os.Mkdir(dir, 0o700))
	link, err := os.ReadFile(filepath.Join(dir+"-old", ".git"))
	f.do(err)
	f.do(os.WriteFile(filepath.Join(dir, ".git"), link, 0o600))
	f.do(os.WriteFile(filepath.Join(dir, "foreign"), nil, 0o600))
	reads := 0
	defer func() { afterRead = func(string) {} }()
	afterRead = func(string) { reads++ }
	if _, err := view.Report(t.Context(), f.git, "", nil); err != errMoved || reads != 0 {
		t.Error(reads, err)
	}
}

// A record that is removed while Look waits for its lock is an unknown workspace.
func TestPreviewRemovedRecord(t *testing.T) {
	f, view, _ := lane(t)
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	lock, err := records.Lock(view.Handle)
	f.do(err)
	entry := f.record(view.Handle)
	entry.Unresolved = true // So that Look locks the record.
	f.do(lock.Write(recordVersion, entry))
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(lockWait / 3)
		if err := os.Remove(filepath.Join(f.state, recordKind, view.Handle+".json")); err != nil {
			t.Error(err)
		}
		lock.Close()
	}()
	if _, err := Look(f.setup.StateDir, f.setup.WorkspaceDir, f.setup.Principal, view.Handle); err != ErrUnknown {
		t.Error(err)
	}
	<-done
}

// A line of the remote that holds no commit ID gives no tip.
func TestTipNotACommit(t *testing.T) {
	f, view, _ := lane(t)
	shim := filepath.Join(t.TempDir(), "shim")
	f.do(os.WriteFile(shim, []byte("#!/bin/sh\ncase \"$*\" in *' ls-remote '*) printf 'none\\trefs/heads/topic\\n'; exit;; esac\n"+
		"exec git \"$@\"\n"), 0o700))
	git, err := gitcmd.New(shim)
	f.do(err)
	if tip, _, err := f.setup.Remote.Tip(t.Context(), git, view.Clone, "topic", time.Minute); tip != "" || err != errTip {
		t.Error(tip, err)
	}
}

// The token never goes to a URL that Git cannot be trusted with.
func TestTipNeedsAValidRemote(t *testing.T) {
	if _, _, err := (Remote{URL: "http://192.0.2.1/repo.git", Branch: "main"}).Tip(t.Context(), nil, gitcmd.Repo{}, "topic", 0); err != errRemote {
		t.Error(err)
	}
}

// The commit of a publication is not a commit by hand, also below a newer
// record, and an unfinished one does not hide the workspace.
func TestPreviewPublished(t *testing.T) {
	f, view, dir := lane(t)
	git := func(args ...string) string { return f.output(dir, args...) }
	commit := func(message string) string {
		git("commit", "--quiet", "--allow-empty", "-m", message)
		return git("rev-parse", "HEAD")
	}
	first := commit("first")
	second := commit("second")
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	entry := f.record(view.Handle)
	below := &Pending{Request: contract.PublishRequest{ExpectedTip: "absent", Snapshot: "s"}, Parent: view.Base, Commit: first}
	entry.Publication = &Pending{Request: below.Request, Parent: first, Commit: second, Previous: below}
	entry.Unresolved = true
	lock, err := records.Lock(view.Handle)
	f.do(err)
	f.do(lock.Write(recordVersion, entry))
	f.do(lock.Close())
	view, err = Look(f.state, f.setup.WorkspaceDir, f.setup.Principal, view.Handle)
	f.do(err)
	lanes, err := Lanes(f.state, f.setup.WorkspaceDir, f.setup.Principal, "")
	f.do(err)
	if len(lanes) != 1 || !lanes[0].Unresolved || lanes[0].Path != dir {
		t.Errorf("an unfinished publication: %+v", lanes)
	}

	// other is the commit that the report names as not made by pr-guard, or empty.
	report := func(name, other string) {
		t.Helper()
		got, err := view.Report(t.Context(), f.git, "", nil)
		f.do(err)
		want := []contract.Requirement{}
		if other != "" {
			want = append(want, contract.Requirement{Name: otherHead(other), Evidence: "failed"})
		}
		if !slices.Equal(got.Requirements, want) {
			t.Error(name, got.Requirements)
		}
	}
	for _, id := range []string{second, first} {
		git("reset", "--quiet", "--soft", id)
		report("a publication", "")
	}
	git("reset", "--quiet", "--soft", second)
	report("on the publication", commit("by hand"))
	git("reset", "--quiet", "--soft", view.Base)
	report("beside the publication", commit("beside it"))
}
