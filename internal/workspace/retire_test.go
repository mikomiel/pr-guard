//go:build linux || darwin

package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
)

type retireFixture struct {
	*createFixture
	outside string // A tracked link of each workspace points here.
}

func newRetire(t *testing.T) *retireFixture {
	t.Helper()
	f := &retireFixture{newCreate(t), t.TempDir()}
	f.do(os.WriteFile(filepath.Join(f.outside, "keep"), nil, 0o600))
	f.do(os.WriteFile(filepath.Join(f.seed, ".gitignore"), []byte("*.log\n"), 0o600))
	f.do(os.Symlink(f.outside, filepath.Join(f.seed, "link")))
	f.plain(f.seed, "add", ".gitignore", "link")
	f.push()
	return f
}

// lane is a new workspace with its directory.
func (f *retireFixture) lane() (string, string) {
	f.t.Helper()
	handle, err := f.create(f.t.Context(), "")
	f.do(err)
	return handle, filepath.Join(f.setup.WorkspaceDir, handle)
}

func (f *retireFixture) retire(handle string, pull error) (contract.Retired, error) {
	return Retire(f.t.Context(), f.git, f.setup, testLabel, handle, "", pulls(pull))
}

var errPull = errors.New("an open pull request")

// pulls settles nothing and answers pull for the pull requests.
func pulls(pull error) Guard {
	return Guard{
		Settle: func(context.Context, *Publication, string) error { return nil },
		Pulls:  func(context.Context) error { return pull },
	}
}

// commit changes a file of a workspace and commits it.
func (f *retireFixture) commit(dir, content string) string {
	f.t.Helper()
	f.do(os.WriteFile(filepath.Join(dir, "note"), []byte(content), 0o600))
	f.plain(dir, "commit", "--quiet", "-am", content)
	return f.output(dir, "rev-parse", "HEAD")
}

// gone checks a removal that succeeded.
func (f *retireFixture) gone(handle string, got contract.Retired, err error, kept ...string) {
	f.t.Helper()
	want := []contract.Kept{}
	for _, name := range kept {
		want = append(want, contract.Kept{Kind: contract.KeptBranch, Name: name})
	}
	if err != nil || got.Handle != handle || got.Repository != "sample" || got.Kept == nil || !slices.Equal(got.Kept, want) {
		f.t.Fatalf("got %+v, %v, want %v", got, err, want)
	}
	for _, name := range append(f.names(), f.hidden()...) {
		if strings.Contains(name, handle) {
			f.t.Error("left", name)
		}
	}
	if _, err := os.Lstat(filepath.Join(f.outside, "keep")); err != nil {
		f.t.Error("a link was followed:", err)
	}
}

// hidden lists what a removal has moved.
func (f *retireFixture) hidden() []string {
	found, err := filepath.Glob(f.setup.WorkspaceDir + "/.*")
	f.do(err)
	return found
}

// whole checks a workspace that a refusal left as it was.
func (f *retireFixture) whole(handle string, before record, err error, want string) {
	f.t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		f.t.Errorf("error %v, want %q", err, want)
	} else if strings.Contains(err.Error(), filepath.Dir(f.state)) || strings.Contains(err.Error(), "127.0.0.1") {
		f.t.Errorf("private text: %v", err)
	}
	after := f.record(handle)
	if after.Unresolved != before.Unresolved || after.Removal != nil || after.LeaseEnd.Before(before.LeaseEnd) ||
		location(f.setup.WorkspaceDir, handle, f.record(handle)) == "" && !before.Unresolved || f.hidden() != nil {
		f.t.Errorf("%s: not whole: %+v %v", want, after, f.hidden())
	}
}

func (f *retireFixture) edit(handle string, change func(*record)) {
	f.t.Helper()
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	lock, err := records.Lock(handle)
	f.do(err)
	defer lock.Close()
	entry := f.record(handle)
	change(&entry)
	f.do(lock.Write(recordVersion, entry))
}

func TestRetire(t *testing.T) {
	f := newRetire(t)
	handle, _ := f.lane()
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err)
	if lanes, err := Lanes(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel); err != nil || len(lanes) != 0 {
		t.Error(lanes, err)
	}
	if _, err := f.retire(handle, nil); err != ErrUnknown {
		t.Error("repeat:", err)
	}
	defer func(old func() string) { newHandle = old }(newHandle)
	newHandle = func() string { return handle }
	f.refused(t.Context(), "", store.ErrTaken)
}

func TestRetireRefused(t *testing.T) {
	f := newRetire(t)
	write := func(dir, name, content string) {
		f.do(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	admin := func(dir, name string) {
		write(f.output(dir, "rev-parse", "--absolute-git-dir"), name, f.output(dir, "rev-parse", "HEAD")+"\n")
	}
	for _, test := range []struct {
		want string
		act  func(dir string)
	}{
		{"uncommitted changes \"new\"", func(dir string) { write(dir, "new", "x") }},
		{"uncommitted changes \"note\"", func(dir string) { write(dir, "note", "x") }},
		{"uncommitted changes \"note\"", func(dir string) { f.plain(dir, "rm", "--quiet", "--cached", "note") }},
		{"uncommitted changes \"note\"", func(dir string) {
			f.plain(dir, "update-index", "--assume-unchanged", "note")
			write(dir, "note", "x")
		}},
		{"uncommitted changes \"note\"", func(dir string) {
			f.plain(dir, "update-index", "--skip-worktree", "note")
			write(dir, "note", "x")
		}},
		{"ignored files, move or delete them \"a.log\"", func(dir string) { write(dir, "a.log", "x") }},
		{"uncommitted changes \"inner/.git\"", func(dir string) { f.plain(dir, "init", "--quiet", "inner") }},
		{"a merge, rebase or pick", func(dir string) { admin(dir, "MERGE_HEAD") }},
		{"a merge, rebase or pick", func(dir string) { admin(dir, "CHERRY_PICK_HEAD") }},
		{"index.lock", func(dir string) { admin(dir, "index.lock") }},
		{"exists only in this workspace", func(dir string) { f.commit(dir, "only here") }},
		{"exists only in this workspace", func(dir string) { // Only the reflog has it.
			f.commit(dir, "reset away")
			f.plain(dir, "reset", "--quiet", "--hard", "HEAD^")
		}},
		{"exists only in this workspace", func(dir string) { // Only a ref of the worktree has it.
			commit := f.output(dir, "commit-tree", "-p", "HEAD", "-m", "own", "HEAD^{tree}")
			f.plain(dir, "update-ref", "refs/worktree/own", commit)
		}},
		{"no longer the worktree", func(dir string) {
			f.do(os.Rename(dir, dir+"-old"))
			f.do(os.Mkdir(dir, 0o700))
		}},
	} {
		handle, dir := f.lane()
		before := f.record(handle)
		test.act(dir)
		_, err := f.retire(handle, nil)
		if test.want == "no longer the worktree" {
			if err != errMoved || f.record(handle).Removal != nil {
				t.Error(err)
			}
			continue
		}
		f.whole(handle, before, err, test.want)
	}

	handle, _ := f.lane()
	for _, test := range []struct {
		label, discard string
		pull           error
		change         func(*record)
		want           error
	}{
		{label: "other", want: ErrNotHolder},
		{label: "other", change: func(r *record) { r.Holder = "" }, want: ErrNotHolder},
		// An unfinished preparation.
		{change: func(r *record) { r.Unresolved = true }, discard: "x", pull: errPull, want: ErrPending},
		{change: func(r *record) { r.Unresolved, r.Inode = true, 0 }, want: ErrPending},
		{discard: strings.Repeat("0", 64), pull: errPull, want: ErrNoDiscard},
		{pull: errPull, want: errPull},
		{change: func(r *record) { r.Repository = "another" }, want: ErrUnavailable},
	} {
		old := f.record(handle)
		if test.change != nil {
			f.edit(handle, test.change)
		}
		before := f.record(handle)
		label := testLabel
		if test.label != "" {
			label = test.label
		}
		_, err := Retire(t.Context(), f.git, f.setup, label, handle, test.discard, pulls(test.pull))
		if !errors.Is(err, test.want) || f.record(handle) != before {
			t.Error(err, test.want)
		}
		f.edit(handle, func(r *record) { *r = old })
	}
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	lock, err := records.Lock(handle)
	f.do(err)
	if _, err := f.retire(handle, nil); err != store.ErrBusy {
		t.Error("running write:", err)
	}
	f.do(lock.Close())
	before := f.record(handle)
	f.fail.Store(true)
	_, err = f.retire(handle, nil)
	f.whole(handle, before, err, "cannot fetch the target branch")
}

// Work that is in the target branch or somewhere else does not stop a removal.
func TestRetireCommits(t *testing.T) {
	f := newRetire(t)
	remote := filepath.Join(filepath.Dir(f.state), "repo.git")

	handle, dir := f.lane()
	f.commit(dir, "on the remote branch")
	f.plain(dir, "push", "--quiet", remote, "HEAD:refs/heads/"+handle)
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err, handle)

	// The remote branch can be ahead of the workspace.
	handle, dir = f.lane()
	f.commit(dir, "below the remote tip")
	f.plain(dir, "push", "--quiet", remote, "HEAD:refs/heads/"+handle)
	f.plain(dir, "reset", "--quiet", "--hard", "HEAD^")
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, handle)

	// The remote branch can have work that the workspace never had.
	handle, _ = f.lane()
	other := f.output(f.seed, "commit-tree", "-p", "main", "-m", "other work", "main^{tree}")
	f.plain(f.seed, "push", "--quiet", remote, other+":refs/heads/"+handle)
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, handle)

	// Also with a commit that the clone does not have.
	handle, dir = f.lane()
	f.commit(dir, "updated on the forge")
	f.plain(dir, "push", "--quiet", remote, "HEAD:refs/heads/"+handle)
	f.plain(f.seed, "fetch", "--quiet", remote, handle)
	newer := f.output(f.seed, "commit-tree", "-p", "FETCH_HEAD", "-m", "update", "FETCH_HEAD^{tree}")
	f.plain(f.seed, "push", "--quiet", remote, newer+":refs/heads/"+handle)
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, handle)

	// Each name in kept is one that a client accepts.
	handle, dir = f.lane()
	odd := f.commit(dir, "odd names")
	f.plain(dir, "update-ref", "refs/heads/-x", odd)
	f.plain(dir, "update-ref", "refs/heads/a\u3000b", odd)
	f.plain(dir, "update-ref", "refs/heads/@", odd)
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, "refs/heads/-x", "refs/heads/@", "a\u3000b")

	// The advice of the refusal keeps a commit that only the reflog has.
	handle, dir = f.lane()
	draft := f.commit(dir, "draft")
	f.plain(dir, "reset", "--quiet", "--hard", "HEAD^")
	advice := "in its reflog, in its record or in a ref of its own, to keep it run git branch NAME " + draft
	if _, err := f.retire(handle, nil); err == nil || !strings.HasSuffix(err.Error(), advice) {
		t.Error(err)
	}
	f.plain(dir, "branch", "task/draft", draft)
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, "task/draft")

	// A name that is not UTF-8 keeps nothing. Some file systems refuse it.
	handle, dir = f.lane()
	odd = f.commit(dir, "not UTF-8")
	if f.command(dir, "update-ref", "refs/heads/bad\xff", odd).Run() == nil {
		before := f.record(handle)
		_, err = f.retire(handle, nil)
		f.whole(handle, before, err, "exists only in this workspace")
		f.plain(dir, "update-ref", "-d", "refs/heads/bad\xff")
	}

	handle, dir = f.lane()
	commit := f.commit(dir, "on a branch of the clone")
	f.plain(dir, "branch", "task/kept", commit)
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, "task/kept")

	// A squash: the target branch gets the same content as another commit.
	handle, dir = f.lane()
	f.commit(dir, "squashed")
	f.plain(dir, "push", "--quiet", remote, "HEAD:refs/heads/"+handle)
	f.do(os.WriteFile(filepath.Join(f.seed, "note"), []byte("squashed"), 0o600))
	f.plain(f.seed, "add", "note")
	f.push()
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err)

	// A squash too, but an earlier commit has a file that the target never got.
	handle, dir = f.lane()
	f.do(os.WriteFile(filepath.Join(dir, "draft"), []byte("only here"), 0o600))
	f.plain(dir, "add", "draft")
	f.commit(dir, "with a draft")
	f.plain(dir, "rm", "--quiet", "draft")
	f.commit(dir, "squashed again")
	f.do(os.WriteFile(filepath.Join(f.seed, "note"), []byte("squashed again"), 0o600))
	f.plain(f.seed, "add", "note")
	f.push()
	before := f.record(handle)
	_, err = f.retire(handle, nil)
	f.whole(handle, before, err, "exists only in this workspace")

	handle, dir = f.lane()
	f.commit(dir, "merged as it is")
	f.plain(dir, "push", "--quiet", remote, "HEAD:main")
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err)
}

// The stash is of the whole clone, so each removal names it.
func TestRetireStash(t *testing.T) {
	f := newRetire(t)
	handle, dir := f.lane()
	other, _ := f.lane()
	f.do(os.WriteFile(filepath.Join(dir, "note"), []byte("stashed"), 0o600))
	f.plain(dir, "stash", "--quiet")
	for _, handle := range []string{handle, other} {
		got, err := f.retire(handle, nil)
		f.gone(handle, got, err, "refs/stash")
	}
}

// While a removal runs, it is a running write, not an unresolved one.
func TestRetireRunning(t *testing.T) {
	f := newRetire(t)
	defer func() { step = func(string) {} }()
	handle, _ := f.lane()
	seen := 0
	step = func(now string) {
		if now == "recorded" || now == "detached" {
			seen++
			if _, err := Look(f.state, f.setup.WorkspaceDir, "agent", handle); err != store.ErrBusy {
				t.Error(now, err)
			}
		}
	}
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err)
	if seen != 2 {
		t.Error(seen)
	}
}

// A refusal leaves no lock of Git behind, and keeps one that was there.
func TestRetireWorktreeLock(t *testing.T) {
	f := newRetire(t)
	defer func() { step = func(string) {} }()
	for _, mine := range []string{"", "mine\n"} {
		handle, dir := f.lane()
		file := filepath.Join(f.output(dir, "rev-parse", "--absolute-git-dir"), "locked")
		if mine != "" {
			f.do(os.WriteFile(file, []byte(mine), 0o600))
		}
		before := f.record(handle)
		step = func(now string) {
			if now == "detached" {
				f.do(os.WriteFile(filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing", "late"), nil, 0o600))
			}
		}
		_, err := f.retire(handle, nil)
		f.whole(handle, before, err, "uncommitted changes")
		if content, _ := os.ReadFile(file); string(content) != mine {
			t.Errorf("the lock: %q, want %q", content, mine)
		}
	}
}

// What changes between the first look and the last one stays.
func TestRetireLateWork(t *testing.T) {
	f := newRetire(t)
	defer func() { step = func(string) {} }()
	for _, test := range []struct {
		at, want string
		act      func(dir, moved string)
	}{
		{"recorded", "uncommitted changes", func(dir, _ string) { f.do(os.WriteFile(filepath.Join(dir, "late"), nil, 0o600)) }},
		{"moved", "exists only in this workspace", func(_, moved string) {
			f.commit(moved, "late commit")
			f.plain(moved, "reset", "--quiet", "--hard", "HEAD^")
		}},
		{"detached", "uncommitted changes", func(_, moved string) {
			// No Git in the moved directory can make a commit now.
			if f.command(moved, "commit", "--allow-empty", "-m", "too late").Run() == nil {
				t.Error("a commit was made")
			}
			f.do(os.WriteFile(filepath.Join(moved, "late"), nil, 0o600))
		}},
		{"recorded", "no longer the worktree", func(dir, _ string) {
			f.do(os.Rename(dir, dir+"-old"))
			f.do(os.Mkdir(dir, 0o700))
			f.do(os.WriteFile(filepath.Join(dir, "other"), nil, 0o600))
		}},
	} {
		handle, dir := f.lane()
		before := f.record(handle)
		step = func(now string) {
			if now == test.at {
				test.act(dir, filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing"))
			}
		}
		_, err := f.retire(handle, nil)
		if test.want != "no longer the worktree" {
			f.whole(handle, before, err, test.want)
			continue
		}
		if _, gone := os.Lstat(filepath.Join(dir, "other")); err != errMoved || gone != nil || f.record(handle).Unresolved {
			t.Error(err, gone)
		}
	}
}

const retireKill = "RETIRE_TEST_KILL"

// TestRetireKilled is the process that the tests below start and kill.
func TestRetireKilled(t *testing.T) {
	when, state := os.Getenv(retireKill), os.Getenv("RETIRE_TEST_STATE")
	if when == "" {
		t.Skip("only a helper process")
	}
	root := filepath.Dir(state)
	git, err := gitcmd.New(filepath.Join(root, "git"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := secret.Read(t.Context(), secret.Source{File: filepath.Join(root, "token")})
	if err != nil {
		t.Fatal(err)
	}
	setup := Setup{StateDir: state, WorkspaceDir: os.Getenv("RETIRE_TEST_DIR"), Principal: "agent", MaxWorkspaces: 20,
		Remote: Remote{Alias: "sample", URL: os.Getenv("RETIRE_TEST_URL"), Branch: "main", Token: token}}
	step = func(now string) {
		if now == when {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	_, err = Retire(t.Context(), git, setup, testLabel, os.Getenv("RETIRE_TEST_HANDLE"), "", pulls(nil))
	t.Fatal("the process was not killed: ", err)
}

func (f *retireFixture) kill(at, handle string) {
	f.t.Helper()
	helper := exec.Command(os.Args[0], "-test.run=^TestRetireKilled$", "-test.v")
	helper.Env = append(os.Environ(), retireKill+"="+at, "RETIRE_TEST_STATE="+f.state, "RETIRE_TEST_HANDLE="+handle,
		"RETIRE_TEST_DIR="+f.setup.WorkspaceDir, "RETIRE_TEST_URL="+f.remote.URL)
	out, err := helper.CombinedOutput()
	if status, ok := helper.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
		f.t.Fatalf("not killed at %s: %v %s", at, err, out)
	}
}

func TestRetireAfterKill(t *testing.T) {
	f := newRetire(t)
	for _, at := range []string{"recorded", "moved", "detached", "proven", "emptying", "emptied", "removed", "pruned", "gone"} {
		handle, _ := f.lane()
		f.kill(at, handle)
		if at == "gone" {
			if _, err := f.retire(handle, nil); err != ErrUnknown {
				t.Error(at, err)
			}
			continue
		}
		if _, err := Look(f.state, f.setup.WorkspaceDir, "agent", handle); err != ErrUnprepared {
			t.Error(at, "preview:", err)
		}
		if got, err := Claim(f.state, "agent", testLabel, handle); err != nil || !got.Unresolved {
			t.Error(at, "claim:", got, err)
		}
		got, err := f.retire(handle, nil)
		f.gone(handle, got, err)
	}
	// Before the last look, a repeat decides again and can leave the workspace.
	handle, dir := f.lane()
	f.kill("detached", handle)
	f.do(os.WriteFile(filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing", "late"), nil, 0o600))
	before := f.record(handle)
	before.Unresolved = false
	_, err := f.retire(handle, nil)
	f.whole(handle, before, err, "uncommitted changes")
	f.do(os.Remove(filepath.Join(dir, "late")))
	f.kill("moved", handle)
	if _, err := f.retire(handle, errPull); err != errPull || f.record(handle).Unresolved || f.hidden() != nil {
		t.Error("open pull request:", err, f.hidden())
	}
}

// "git worktree prune" in the clone must not drop the entry of a stopped removal.
func TestRetireAfterPrune(t *testing.T) {
	f := newRetire(t)
	_, other := f.lane()
	for _, at := range []string{"moved", "detached"} {
		handle, _ := f.lane()
		f.kill(at, handle)
		f.plain(other, "worktree", "prune")
		got, err := f.retire(handle, nil)
		f.gone(handle, got, err)
	}
	// A lost entry stays unresolved.
	handle, _ := f.lane()
	f.kill("detached", handle)
	f.do(os.RemoveAll(filepath.Join(f.state, "clones", "sample.git", "worktrees", handle+".removing")))
	if _, err := f.retire(handle, nil); err != errMoved || !f.record(handle).Unresolved {
		t.Error("lost entry:", err)
	}
}

// Git keeps the repository of a submodule in the entry of the worktree.
func TestRetireSubmodule(t *testing.T) {
	f := newRetire(t)
	sub := t.TempDir()
	f.plain(sub, "init", "--quiet")
	f.plain(sub, "commit", "--quiet", "--allow-empty", "-m", "first")
	f.plain(f.seed, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub, "sub")
	f.push()
	handle, dir := f.lane()
	before := f.record(handle)
	f.plain(dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "update", "--init")
	f.plain(filepath.Join(dir, "sub"), "commit", "--quiet", "--allow-empty", "-m", "only here")
	f.plain(dir, "submodule", "--quiet", "deinit", "-f", "sub")
	_, err := f.retire(handle, nil)
	f.whole(handle, before, err, "submodule repository")
}

// A failure of Git is not the answer "not an ancestor".
func TestRetireUnreadableHistory(t *testing.T) {
	f := newRetire(t)
	handle, dir := f.lane()
	f.commit(dir, "own")
	before := f.record(handle)
	bin, err := exec.LookPath("git")
	f.do(err)
	shim := filepath.Join(t.TempDir(), "shim")
	f.do(os.WriteFile(shim, []byte("#!/bin/sh\ncase \"$*\" in *' merge-base '*) exit 128;; esac\nexec '"+bin+"' \"$@\"\n"), 0o700))
	f.git, err = gitcmd.New(shim)
	f.do(err)
	_, err = f.retire(handle, nil)
	f.whole(handle, before, err, "cannot check the workspace: git merge-base: exit status 128")
}

// A repeat that only deletes removes nothing but the directory that was made.
func TestRetireDeletesOnlyItsDirectory(t *testing.T) {
	f := newRetire(t)
	other := func(path string) string {
		f.do(os.Mkdir(path, 0o700))
		f.do(os.WriteFile(filepath.Join(path, "other"), nil, 0o600))
		return filepath.Join(path, "other")
	}
	stays := func(path string) {
		t.Helper()
		if _, err := os.Lstat(path); err != nil {
			t.Error(err)
		}
	}

	// Somebody put a directory at the path of the workspace.
	handle, dir := f.lane()
	f.kill("proven", handle)
	file := other(dir)
	got, err := f.retire(handle, nil)
	stays(file)
	f.do(os.RemoveAll(dir))
	f.gone(handle, got, err)

	// And at the name that the workspace was moved to.
	handle, _ = f.lane()
	f.kill("proven", handle)
	moved := filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing")
	f.do(os.Rename(moved, moved+"-kept"))
	file = other(moved)
	if _, err := f.retire(handle, nil); err != ErrUncertain {
		t.Error(err)
	}
	stays(file)
	stays(moved + "-kept/note")

	// Also an empty one.
	handle, _ = f.lane()
	f.kill("proven", handle)
	moved = filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing")
	f.do(os.Rename(moved, moved+"-kept"))
	f.do(os.Mkdir(moved, 0o700))
	if _, err := f.retire(handle, nil); err != ErrUncertain {
		t.Error(err)
	}
	stays(moved)

	// A new directory can get the number of the old one, so the .git file counts.
	handle, _ = f.lane()
	f.kill("proven", handle)
	moved = filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing")
	f.do(os.WriteFile(filepath.Join(moved, ".git"), []byte("gitdir: elsewhere\n"), 0o600))
	if _, err := f.retire(handle, nil); err != ErrUncertain {
		t.Error(err)
	}
	stays(moved + "/note")

	// A lost rename leaves the workspace at its path, and a repeat finishes.
	handle, dir = f.lane()
	f.kill("proven", handle)
	f.do(os.Rename(filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing"), dir))
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err)

	// A part that cannot be deleted is never a success.
	handle, _ = f.lane()
	f.kill("proven", handle)
	admin := filepath.Join(f.state, "clones", "sample.git", "worktrees", handle+".removing")
	defer func(old func(*store.Lock) error) { removeRecord = old }(removeRecord)
	removeRecord = func(*store.Lock) error { return fs.ErrPermission }
	if _, err := f.retire(handle, nil); err != ErrUncertain {
		t.Error(err)
	}
	if _, err := os.Lstat(admin); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the entry of the clone:", err)
	}
}

// A record of a removal that lacks a part of it is damaged.
func TestDamagedRemoval(t *testing.T) {
	f := newRetire(t)
	handle, _ := f.lane()
	old := f.record(handle)
	for _, damage := range []func(*record){
		func(r *record) { r.Removal = &removal{Kept: []contract.Kept{}} },
		func(r *record) { r.Removal, r.Unresolved, r.Inode = &removal{Kept: []contract.Kept{}}, true, 0 },
	} {
		f.edit(handle, func(r *record) { *r = old; damage(r) })
		if _, err := f.retire(handle, nil); !errors.Is(err, errDamaged) {
			t.Error(err)
		}
	}
}

// A program in the workspace stops the removal at each of the two looks, and a
// repeat of a removal that only deletes.
func TestRetireInUse(t *testing.T) {
	f := newRetire(t)
	defer func() { step = func(string) {} }()
	for _, at := range []string{"", "detached", "proven"} {
		handle, dir := f.lane()
		moved := filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing")
		before := f.record(handle)
		var end func()
		switch at {
		case "":
			_, end = useStart(t, "wait", dir, "")
		case "detached":
			step = func(now string) {
				if now == at {
					_, end = useStart(t, "wait", moved, "")
				}
			}
		case "proven":
			f.kill(at, handle)
			_, end = useStart(t, "wait", moved, "")
		}
		recorded := false
		if at == "" {
			step = func(string) { recorded = true }
		}
		got, err := f.retire(handle, nil)
		step = func(string) {}
		switch {
		case at != "proven":
			f.whole(handle, before, err, "a program uses the files")
		case !errors.Is(err, ErrInUse):
			t.Error(err)
		default:
			if _, err := os.Lstat(filepath.Join(moved, "note")); err != nil {
				t.Error("removed under a program:", err)
			}
		}
		if !errors.Is(err, ErrInUse) || got.Handle != "" || recorded {
			t.Error(at, got, err, recorded)
		}
		end()
		got, err = f.retire(handle, nil)
		f.gone(handle, got, err)
	}
}

// The last look comes after the check for programs, so it sees what a program
// wrote before it ended.
func TestRetireLateProgram(t *testing.T) {
	f := newRetire(t)
	defer func() { step = func(string) {} }()
	handle, dir := f.lane()
	before := f.record(handle)
	var end func()
	step = func(now string) {
		switch now {
		case "recorded":
			_, end = useStart(t, "wait", dir, "")
		case "looked": // The program writes and ends.
			f.do(os.WriteFile(filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing", "late"), nil, 0o600))
			end()
		}
	}
	_, err := f.retire(handle, nil)
	step = func(string) {}
	end()
	f.whole(handle, before, err, "a program uses the files")
}

// In another workspace_dir, what a removal has moved is not found. That is not
// a removal, and the record stays.
func TestRetireOtherWorkspaceDir(t *testing.T) {
	f := newRetire(t)
	old := f.setup.WorkspaceDir
	for _, at := range []string{"moved", "proven", "emptying"} {
		handle, _ := f.lane()
		f.kill(at, handle)
		before := f.record(handle)
		f.setup.WorkspaceDir = filepath.Join(t.TempDir(), "work")
		got, err := f.retire(handle, nil)
		if err != ErrUncertain || got.Handle != handle || !reflect.DeepEqual(f.record(handle).Removal, before.Removal) {
			t.Error(at, got, err)
		}
		f.setup.WorkspaceDir = old
		got, err = f.retire(handle, nil)
		f.gone(handle, got, err)
	}
}

// A check that cannot tell removes nothing.
func TestRetireUseUnknown(t *testing.T) {
	f := newRetire(t)
	handle, _ := f.lane()
	before := f.record(handle)
	defer func(old int) { useEntries = old }(useEntries)
	useEntries = 0
	_, err := f.retire(handle, nil)
	if !errors.Is(err, ErrInUse) {
		t.Error(err)
	}
	f.whole(handle, before, err, "cannot see whether a program uses")
}

// An unfinished publication stops the removal, unless its commit is proven on
// the remote branch or in the target branch.
func TestRetireUnfinished(t *testing.T) {
	f := newRetire(t)
	remote := filepath.Join(filepath.Dir(f.state), "repo.git")
	unfinished := func(handle, dir, commit string) {
		f.edit(handle, func(r *record) {
			r.Unresolved = true
			r.Publication = &Pending{Request: contract.PublishRequest{Snapshot: "s", ExpectedTip: contract.TipAbsent},
				Parent: r.Base, Commit: commit}
		})
	}
	// lose makes a commit that only the record names, and removes its object.
	lose := func(dir, push string) string {
		commit := f.output(dir, "commit-tree", "-p", "HEAD", "-m", "lost "+push, "HEAD^{tree}")
		if push != "" {
			f.plain(dir, "push", "--quiet", remote, commit+":"+push)
		}
		common := f.output(dir, "rev-parse", "--git-common-dir")
		f.do(os.Remove(filepath.Join(common, "objects", commit[:2], commit[2:])))
		return commit
	}

	handle, dir := f.lane()
	only := f.commit(dir, "only here")
	unfinished(handle, dir, only)
	before := f.record(handle)
	if _, err := f.retire(handle, errPull); err != ErrPending || !reflect.DeepEqual(f.record(handle), before) {
		t.Error(err)
	}
	// The caller gets to settle it first.
	g := pulls(nil)
	g.Settle = func(_ context.Context, p *Publication, tip string) error {
		if tip != contract.TipAbsent || p.View.Handle != handle {
			t.Error(tip, p.View.Handle)
		}
		return p.Store(nil, false)
	}
	_, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, "", g)
	if err == nil || !strings.Contains(err.Error(), "exists only in this workspace") || f.record(handle).Unresolved {
		t.Error(err)
	}

	handle, dir = f.lane()
	unfinished(handle, dir, lose(dir, ""))
	before = f.record(handle)
	_, err = f.retire(handle, nil)
	if err != ErrPending || !reflect.DeepEqual(f.record(handle), before) {
		t.Error("lost and nowhere else:", err)
	}

	handle, dir = f.lane()
	unfinished(handle, dir, lose(dir, "refs/heads/"+handle))
	// A refusal, also of the last look, leaves the publication unfinished.
	f.do(os.WriteFile(filepath.Join(dir, "new"), nil, 0o600))
	before = f.record(handle)
	_, err = f.retire(handle, nil)
	f.whole(handle, before, err, "uncommitted changes")
	f.do(os.Remove(filepath.Join(dir, "new")))
	f.kill("detached", handle)
	if _, err := f.retire(handle, errPull); err != errPull || !f.record(handle).Unresolved {
		t.Error("after a kill:", err)
	}
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err, handle)

	handle, dir = f.lane()
	unfinished(handle, dir, lose(dir, "main"))
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err)
}

// Only a refresh finishes its merge, also if the files show nothing of it.
func TestRetireInterruptedMerge(t *testing.T) {
	f := newRetire(t)
	handle, _ := f.lane()
	base := f.record(handle).Base
	f.edit(handle, func(r *record) { r.Merge = &Merging{Head: base, Commit: base, Base: base} })
	before := f.record(handle)
	if _, err := f.retire(handle, nil); err != ErrMerging || !errors.Is(err, ErrPending) || !reflect.DeepEqual(f.record(handle), before) {
		t.Error(err)
	}
	f.edit(handle, func(r *record) { r.Merge = nil })
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err)
}

// A commit that only the record names is work, also without a ref or a reflog, and
// after its publication was closed.
func TestRetireRecorded(t *testing.T) {
	f := newRetire(t)
	made := func(r *record, commit string) *Pending {
		return &Pending{Request: contract.PublishRequest{Snapshot: "s", ExpectedTip: contract.TipAbsent}, Parent: r.Base, Commit: commit}
	}
	for name, set := range map[string]func(*record, string){
		"unpushed":  func(r *record, commit string) { r.Unpushed = commit },
		"refreshed": func(r *record, commit string) { r.Refreshed = commit },
		"head":      func(r *record, commit string) { r.PullRequest, r.Head = 1, commit },
		"published": func(r *record, commit string) { r.Publication = made(r, commit) },
		"published before": func(r *record, commit string) {
			r.Publication = made(r, r.Base)
			r.Publication.Previous = made(r, commit)
		},
	} {
		handle, dir := f.lane()
		commit := f.commit(dir, name)
		f.edit(handle, func(r *record) { set(r, commit) })
		f.plain(dir, "reset", "--quiet", "--hard", "HEAD^")
		f.plain(dir, "reflog", "expire", "--expire=now", "--all")
		f.plain(dir, "update-ref", "-d", "ORIG_HEAD")
		before := f.record(handle)
		_, err := f.retire(handle, nil)
		f.whole(handle, before, err, "the commit "+commit+" exists only in")
	}
}

// A commit that only another name in the entry of the worktree has is work too.
func TestRetireNamed(t *testing.T) {
	f := newRetire(t)
	for name, set := range map[string]func(dir, commit string){
		"ORIG_HEAD": func(dir, commit string) {},
		"BISECT_HEAD": func(dir, commit string) {
			f.plain(dir, "update-ref", "BISECT_HEAD", commit)
			f.plain(dir, "update-ref", "-d", "ORIG_HEAD")
		},
		"the reflog of a ref": func(dir, commit string) {
			f.plain(dir, "-c", "core.logAllRefUpdates=always", "update-ref", "-m", "x", "refs/worktree/x", commit)
			f.plain(dir, "-c", "core.logAllRefUpdates=always", "update-ref", "-m", "x", "refs/worktree/x", "HEAD")
			f.plain(dir, "update-ref", "-d", "ORIG_HEAD")
		},
	} {
		handle, dir := f.lane()
		commit := f.commit(dir, name)
		f.plain(dir, "reset", "--quiet", "--hard", "HEAD^")
		f.plain(dir, "reflog", "expire", "--expire=now", "--all")
		set(dir, commit)
		before := f.record(handle)
		_, err := f.retire(handle, nil)
		f.whole(handle, before, err, "the commit "+commit+" exists only in")
	}
}

// What is kept stays written for the operator after the record is gone.
func TestRetireNote(t *testing.T) {
	f := newRetire(t)
	handle, dir := f.lane()
	f.plain(dir, "branch", "task/kept", f.commit(dir, "kept"))
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err, "task/kept")
	notes, err := store.Open(f.state, "retired")
	f.do(err)
	defer notes.Close()
	var note retiredNote
	f.do(notes.Read(handle, recordVersion, &note))
	if note.Repository != "sample" || !slices.Equal(note.Kept, got.Kept) {
		t.Error(note)
	}
	// Also an empty list is written, so no older note stays.
	handle, _ = f.lane()
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err)
	note = retiredNote{}
	f.do(notes.Read(handle, recordVersion, &note))
	if note.Repository != "sample" || len(note.Kept) != 0 {
		t.Error(note)
	}
}
