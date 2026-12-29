//go:build linux || darwin

package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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

func TestWorkspaceRootValidationAndFIFO(t *testing.T) {
	t.Run("missing workspace_dir on Lanes is not created", func(t *testing.T) {
		f := newCreate(t)
		top := filepath.Join(filepath.Dir(f.state), "never-created")
		missingParent := filepath.Join(filepath.Dir(f.state), "missing-parent")
		for _, tc := range []struct{ dir, check string }{
			{top, top},
			{filepath.Join(missingParent, "work"), missingParent},
		} {
			lanes, err := Lanes(f.state, tc.dir, f.setup.Principal, testLabel)
			if err != nil || len(lanes) != 0 {
				t.Fatalf("lanes %s: %+v, %v", tc.dir, lanes, err)
			}
			if _, err := os.Lstat(tc.check); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing workspace_dir %s was created: %v", tc.check, err)
			}
		}
	})

	for _, kind := range []string{"symlink", "writable"} {
		t.Run(kind, func(t *testing.T) {
			f, view, _ := lane(t)
			badDir := f.setup.WorkspaceDir
			if kind == "symlink" {
				moved := badDir + "-real"
				f.do(os.Rename(badDir, moved))
				f.do(os.Symlink(moved, badDir))
			} else {
				f.do(os.Chmod(badDir, 0o777))
			}
			if _, err := Look(f.state, badDir, f.setup.Principal, view.Handle); !errors.Is(err, errWorkspaceDir) {
				t.Errorf("Look: %v", err)
			}
			if _, _, err := Occupy(f.state, badDir, f.setup.Principal, view.Handle); !errors.Is(err, errWorkspaceDir) {
				t.Errorf("Occupy: %v", err)
			}
			if _, err := BeginPublication(f.state, badDir, f.setup.Principal, testLabel, view.Handle); !errors.Is(err, errWorkspaceDir) {
				t.Errorf("BeginPublication: %v", err)
			}
			if _, err := BeginRefresh(f.state, badDir, f.setup.Principal, testLabel, view.Handle); !errors.Is(err, errWorkspaceDir) {
				t.Errorf("BeginRefresh: %v", err)
			}
			if _, err := Lanes(f.state, badDir, f.setup.Principal, testLabel); !errors.Is(err, errWorkspaceDir) {
				t.Errorf("Lanes: %v", err)
			}
			if _, err := view.Worktree(); err != errMoved {
				t.Errorf("Worktree: %v", err)
			}
		})
	}

	t.Run("fifo gitfile does not block", func(t *testing.T) {
		f, view, dir := lane(t)
		gitFile := filepath.Join(dir, ".git")
		f.do(os.Remove(gitFile))
		f.do(syscall.Mkfifo(gitFile, 0o600))
		if got := location(f.setup.WorkspaceDir, view.Handle, view.entry); got != "" {
			t.Fatalf("location: %q", got)
		}
		if _, err := view.Worktree(); err != errMoved {
			t.Fatalf("Worktree: %v", err)
		}
		if _, _, err := Occupy(f.state, f.setup.WorkspaceDir, f.setup.Principal, view.Handle); err != ErrNoDirectory {
			t.Fatalf("Occupy: %v", err)
		}
	})
}

func TestReadOnlyOpsAvoidCreatingSubdir(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(base, "work")
	if handle, holds := OfPull(state, "agent", "sample", 1); handle != "" || holds {
		t.Fatalf("OfPull: %q, %t", handle, holds)
	}
	if _, err := Repository(state, "agent", "work-missing"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("Repository: %v", err)
	}
	if lanes, err := Lanes(state, work, "agent", testLabel); err != nil || lanes != nil {
		t.Fatalf("Lanes: %+v, %v", lanes, err)
	}
	if _, err := Look(state, work, "agent", "work-missing"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("Look: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(state, recordKind)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspaces subdir was created: %v", err)
	}

	target := filepath.Join(base, "real-state")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, makeBad := range map[string]func(string) error{
		"writable": func(p string) error { return errors.Join(os.Mkdir(p, 0o700), os.Chmod(p, 0o777)) },
		"symlink":  func(p string) error { return os.Symlink(target, p) },
	} {
		bad := filepath.Join(base, "bad-"+name)
		if err := makeBad(bad); err != nil {
			t.Fatal(name, err)
		}
		if _, err := Repository(bad, "agent", "work-missing"); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s Repository: %v", name, err)
		}
		if _, err := Lanes(bad, work, "agent", testLabel); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s Lanes: %v", name, err)
		}
		if _, err := Look(bad, work, "agent", "work-missing"); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s Look: %v", name, err)
		}
	}

	missingParent := filepath.Join(base, "no-parent", "state")
	if _, err := Lanes(missingParent, work, "agent", testLabel); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing parent Lanes: %v", err)
	}
}

func TestViewRenew(t *testing.T) {
	f, view, _ := lane(t)
	past := time.Now().UTC().Add(-time.Minute)
	records, err := store.OpenExisting(f.state, recordKind)
	f.do(err)
	lock := mustLock(t, records, view.Handle)
	entry := f.record(view.Handle)
	entry.LeaseEnd = past
	f.do(lock.Write(recordVersion, entry))
	f.do(lock.Close())
	records.Close()

	if err := view.Renew(testLabel); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if got := f.record(view.Handle).LeaseEnd; !got.After(time.Now().UTC()) {
		t.Fatalf("LeaseEnd not renewed: %v", got)
	}

	// Missing records directory must fail without recreating it.
	recDir := filepath.Join(f.state, recordKind)
	f.do(os.RemoveAll(recDir))
	err = view.Renew(testLabel)
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing records dir Renew: got %v, want ErrUnavailable+ErrNotExist", err)
	}
	if _, statErr := os.Lstat(recDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Renew recreated missing records dir: %v", statErr)
	}

	// Missing state directory must fail without recreating it.
	missingState := filepath.Join(filepath.Dir(f.state), "missing-state")
	missingView := *view
	missingView.stateDir = missingState
	err = missingView.Renew(testLabel)
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing state dir Renew: got %v, want ErrUnavailable+ErrNotExist", err)
	}
	if _, statErr := os.Lstat(missingState); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Renew recreated missing state dir: %v", statErr)
	}

	// Symlink state directory must be refused.
	symState := filepath.Join(filepath.Dir(f.state), "sym-state")
	f.do(os.Symlink(f.state, symState))
	symView := *view
	symView.stateDir = symState
	if err := symView.Renew(testLabel); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("symlink state dir Renew: got %v, want ErrUnavailable", err)
	}

	// Unreadable records directory (non-root only).
	if os.Geteuid() != 0 {
		f.do(os.Mkdir(recDir, 0o000))
		t.Cleanup(func() { os.Chmod(recDir, 0o700) })
		if err := view.Renew(testLabel); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("unreadable records dir Renew: got %v, want ErrUnavailable", err)
		}
	}
}
