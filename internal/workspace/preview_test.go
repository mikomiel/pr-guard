//go:build linux || darwin

package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	if _, err := view.Report(t.Context(), f.git, f.setup.Remote.Branch, "", nil); err != errMoved || reads != 2*files {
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
	if _, err := view.Report(t.Context(), f.git, f.setup.Remote.Branch, "", nil); err != errMoved || reads != 0 {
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
