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
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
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
	f.setup.ArchiveLimit = 1 << 20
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

// mustLock waits briefly for a record lock so a sibling test's fork cannot
// make test setup fail with a transient store.ErrBusy (see store.Lock.Close).
func mustLock(t *testing.T, dir *store.Dir, name string) *store.Lock {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lock, err := waitLock(ctx, dir, name)
	if err != nil {
		t.Fatal(err)
	}
	return lock
}

// logInUse logs each program that the check finds, for a test that expects none.
// Between fork and exec, a child of this process still has its command line.
func logInUse(t *testing.T) func(int) {
	return func(pid int) {
		dir := filepath.Join("/proc", strconv.Itoa(pid)) // Not on macOS.
		stat, _ := os.ReadFile(filepath.Join(dir, "stat"))
		args, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		if len(stat) > 80 {
			stat = stat[:80]
		}
		t.Logf("in use by process %d, this is %d: stat %q, command %q", pid, os.Getpid(), stat, args)
	}
}

func (f *retireFixture) edit(handle string, change func(*record)) {
	f.t.Helper()
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	lock := mustLock(f.t, records, handle)
	defer lock.Close()
	entry := f.record(handle)
	change(&entry)
	f.do(lock.Write(recordVersion, entry))
}

func TestRetire(t *testing.T) {
	t.Parallel()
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
	ctx := withHooks(t.Context(), hooks{newHandle: func() string { return handle }})
	f.refused(ctx, "", store.ErrTaken)
}

func TestRetireRefused(t *testing.T) {
	t.Parallel()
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
		{discard: strings.Repeat("0", 64), pull: errPull, want: errPull},
		{discard: strings.Repeat("0", 64), want: ErrNotConfirmed},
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
	lock := mustLock(t, records, handle)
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
	t.Parallel()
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

// A branch at an earlier commit is still there too, so kept names it.
func TestRetireEarlierBranch(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	remote := filepath.Join(filepath.Dir(f.state), "repo.git")
	begin := func(name string) (string, string) {
		handle, dir := f.lane()
		f.plain(dir, "branch", name+"/start") // In the target branch, so not named.
		f.commit(dir, name+" early")
		f.plain(dir, "branch", name+"/early")
		f.commit(dir, name+" late")
		return handle, dir
	}

	handle, dir := begin("local")
	f.plain(dir, "branch", "local/late")
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err, "local/late", "local/early")

	handle, dir = begin("remote")
	f.plain(dir, "push", "--quiet", remote, "HEAD:refs/heads/"+handle)
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, handle, "remote/early")

	// Below a commit that only the reflog has.
	handle, dir = begin("reset")
	f.plain(dir, "branch", "reset/late")
	f.plain(dir, "reset", "--quiet", "--hard", "HEAD^^")
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, "reset/late", "reset/early")

	handle, dir = begin("discard")
	got, err = Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
	if err != nil || len(got.Kept) != 2 || got.Kept[0] != (contract.Kept{Kind: contract.KeptBranch, Name: "discard/early"}) ||
		got.Kept[1].Kind != contract.KeptArchive {
		t.Errorf("got %+v, %v", got, err)
	}

	// The squash has landed, but the branch has a state that the target never had.
	handle, _ = begin("squash")
	f.do(os.WriteFile(filepath.Join(f.seed, "note"), []byte("squash late"), 0o600))
	f.plain(f.seed, "add", "note")
	f.push()
	got, err = f.retire(handle, nil)
	f.gone(handle, got, err, "squash/early")
}

// The stash is of the whole clone, so each removal names it.
func TestRetireStash(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	f := newRetire(t)
	handle, _ := f.lane()
	seen := 0
	ctx := withHooks(t.Context(), hooks{step: func(now string) {
		if now == "recorded" || now == "detached" {
			seen++
			if _, err := Look(f.state, f.setup.WorkspaceDir, "agent", handle); err != store.ErrBusy {
				t.Error(now, err)
			}
		}
	}})
	got, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
	f.gone(handle, got, err)
	if seen != 2 {
		t.Error(seen)
	}
}

// A refusal leaves no lock of Git behind, and keeps one that was there.
func TestRetireWorktreeLock(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	for _, mine := range []string{"", "mine\n"} {
		handle, dir := f.lane()
		file := filepath.Join(f.output(dir, "rev-parse", "--absolute-git-dir"), "locked")
		if mine != "" {
			f.do(os.WriteFile(file, []byte(mine), 0o600))
		}
		before := f.record(handle)
		ctx := withHooks(t.Context(), hooks{inUseBy: logInUse(t), step: func(now string) {
			if now == "detached" {
				f.do(os.WriteFile(filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing", "late"), nil, 0o600))
			}
		}})
		_, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
		f.whole(handle, before, err, "uncommitted changes")
		if content, _ := os.ReadFile(file); string(content) != mine {
			t.Errorf("the lock: %q, want %q", content, mine)
		}
	}
}

// What changes between the first look and the last one stays.
func TestRetireLateWork(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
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
		ctx := withHooks(t.Context(), hooks{inUseBy: logInUse(t), step: func(now string) {
			if now == test.at {
				test.act(dir, filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing"))
			}
		}})
		_, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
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
	setup := Setup{ArchiveLimit: 1 << 20, StateDir: state, WorkspaceDir: os.Getenv("RETIRE_TEST_DIR"), Principal: "agent", MaxWorkspaces: 20,
		Remote: Remote{Alias: "sample", URL: os.Getenv("RETIRE_TEST_URL"), Branch: "main", Token: token}}
	step = func(now string) {
		if now == when {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	_, err = Retire(t.Context(), git, setup, testLabel, os.Getenv("RETIRE_TEST_HANDLE"), os.Getenv("RETIRE_TEST_DISCARD"), pulls(nil))
	t.Fatal("the process was not killed: ", err)
}

func (f *retireFixture) kill(at, handle string, discard ...string) {
	f.t.Helper()
	helper := exec.Command(os.Args[0], "-test.run=^TestRetireKilled$", "-test.v")
	helper.Env = append(os.Environ(), retireKill+"="+at, "RETIRE_TEST_STATE="+f.state, "RETIRE_TEST_HANDLE="+handle,
		"RETIRE_TEST_DISCARD="+strings.Join(discard, ""), "RETIRE_TEST_DIR="+f.setup.WorkspaceDir, "RETIRE_TEST_URL="+f.remote.URL)
	out, err := helper.CombinedOutput()
	if status, ok := helper.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
		f.t.Fatalf("not killed at %s: %v %s", at, err, out)
	}
}

func TestRetireAfterKill(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	ctx := withHooks(t.Context(), hooks{removeRecord: func(*store.Lock) error { return fs.ErrPermission }})
	if _, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil)); err != ErrUncertain {
		t.Error(err)
	}
	if _, err := os.Lstat(admin); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the entry of the clone:", err)
	}
}

// A file that cannot be deleted is never a success, and a repeat finishes.
func TestRetireUndeletable(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root deletes every file")
	}
	f := newRetire(t)
	handle, _ := f.lane()
	moved := filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing")
	t.Cleanup(func() { os.Chmod(f.setup.WorkspaceDir, 0o700) })
	ctx := withHooks(t.Context(), hooks{step: func(now string) {
		if now == "proven" {
			f.do(os.Chmod(f.setup.WorkspaceDir, 0o500))
		}
	}})
	_, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
	if _, left := os.Lstat(moved); err != ErrUncertain || left != nil {
		t.Fatal(err, left)
	}
	f.do(os.Chmod(f.setup.WorkspaceDir, 0o700))
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err)
}

func TestMakeDirsWritable(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	ext := t.TempDir()
	if err := os.Chmod(ext, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ext, 0o700) })

	ro := filepath.Join(base, "ro")
	nested := filepath.Join(ro, "nested")
	zero := filepath.Join(nested, "zero")
	four := filepath.Join(nested, "four")
	file := filepath.Join(nested, "file")
	for _, d := range []string{ro, nested, zero, four} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(d, 0o700) })
	}
	if err := os.WriteFile(file, []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ext, filepath.Join(ro, "extlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ext, filepath.Join(base, "extlink")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		mode fs.FileMode
	}{
		{four, 0o400},
		{zero, 0o000},
		{nested, 0o555},
		{ro, 0o500},
	} {
		if err := os.Chmod(tc.path, tc.mode); err != nil {
			t.Fatal(err)
		}
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := makeDirsWritable(root, "ro"); err != nil {
		t.Fatal(err)
	}
	if err := makeDirsWritable(root, "extlink"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path string
		want fs.FileMode
	}{
		{ro, 0o700},
		{nested, 0o755},
		{zero, 0o700},
		{four, 0o700},
		{file, 0o400},
		{ext, 0o500},
	} {
		info, err := os.Lstat(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != tc.want {
			t.Errorf("%s: mode %#o, want %#o", tc.path, got, tc.want)
		}
	}
}

func TestRetireAndCleanReadOnlyDir(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	h1, d1 := f.lane()
	ro1 := filepath.Join(d1, "ro")
	f.do(os.Mkdir(ro1, 0o700))
	t.Cleanup(func() { os.Chmod(ro1, 0o700) })
	f.do(os.WriteFile(filepath.Join(ro1, "file"), []byte("data"), 0o600))
	f.plain(d1, "add", "ro/file")
	f.plain(d1, "commit", "--quiet", "-m", "ro")
	remote := filepath.Join(filepath.Dir(f.state), "repo.git")
	f.plain(d1, "push", "--quiet", remote, "HEAD:main")
	f.do(os.Chmod(ro1, 0o500))
	got, err := f.retire(h1, nil)
	f.gone(h1, got, err)

	h2, d2 := f.lane()
	ro2 := filepath.Join(d2, "ro-clean")
	f.do(os.Mkdir(ro2, 0o700))
	t.Cleanup(func() { os.Chmod(ro2, 0o700) })
	f.landMerge(d2, "ro-clean/file", "data")
	f.do(os.Chmod(ro2, 0o500))
	f.releaseLease(h2)
	res, err := f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Handle != h2 {
		t.Fatalf("clean got removed=%+v kept=%+v", res.Removed, res.Kept)
	}
	if _, err := os.Lstat(d2); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("workspace still present: %v", err)
	}
}

// A record of a removal that lacks a part of it is damaged.
func TestDamagedRemoval(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	f := newRetire(t)
	for _, at := range []string{"", "detached", "proven"} {
		handle, dir := f.lane()
		moved := filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing")
		before := f.record(handle)
		var end func()
		var fn func(string)
		switch at {
		case "":
			_, end = useStart(t, "wait", dir, "")
		case "detached":
			fn = func(now string) {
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
			fn = func(string) { recorded = true }
		}
		ctx := t.Context()
		if fn != nil {
			ctx = withHooks(ctx, hooks{step: fn})
		}
		got, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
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

func TestRetireDiscardInUse(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	handle, dir, snapshot := f.dirty()
	before := f.record(handle)
	_, end := useStart(t, "wait", dir, "")
	got, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, snapshot, pulls(nil))
	f.whole(handle, before, err, "a program uses the files")
	if _, gone := os.Lstat(filepath.Join(dir, "new")); !errors.Is(err, ErrInUse) || got.Handle != "" || gone != nil {
		t.Error(got, err, gone)
	}
	end()
	got, err = Retire(t.Context(), f.git, f.setup, testLabel, handle, snapshot, pulls(nil))
	f.discarded(handle, got, err)
}

// The last look comes after the check for programs, so it sees what a program
// wrote before it ended.
func TestRetireLateProgram(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	handle, dir := f.lane()
	before := f.record(handle)
	var end func()
	ctx := withHooks(t.Context(), hooks{step: func(now string) {
		switch now {
		case "recorded":
			_, end = useStart(t, "wait", dir, "")
		case "looked": // The program writes and ends.
			f.do(os.WriteFile(filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing", "late"), nil, 0o600))
			end()
		}
	}})
	_, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
	end()
	f.whole(handle, before, err, "a program uses the files")
}

// In another workspace_dir, what a removal has moved is not found. That is not
// a removal, and the record stays.
func TestRetireOtherWorkspaceDir(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	f := newRetire(t)
	made := func(r *record, commit string) *Pending {
		return &Pending{Request: contract.PublishRequest{Snapshot: "s", ExpectedTip: contract.TipAbsent}, Parent: r.Base, Commit: commit}
	}
	for name, set := range map[string]func(*record, string){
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

// An unconfirmed push of a refresh is for refresh to finish, unless its commit
// is on the remote branch or in the target branch.
func TestRetireUnpushed(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	remote := filepath.Join(filepath.Dir(f.state), "repo.git")
	for name, publish := range map[string]func(handle, dir string){
		"":              func(string, string) {},
		"remote branch": func(handle, dir string) { f.plain(dir, "push", "--quiet", remote, "HEAD:refs/heads/"+Branch(handle)) },
		"target branch": func(_, dir string) { f.plain(dir, "push", "--quiet", remote, "HEAD:refs/heads/main") },
	} {
		handle, dir := f.lane()
		commit := f.commit(dir, "merged "+name)
		publish(handle, dir)
		f.edit(handle, func(r *record) { r.Unpushed, r.Refreshed = commit, commit })
		before := f.record(handle)
		got, err := f.retire(handle, nil)
		switch name {
		case "":
			f.whole(handle, before, err, "the push of a refresh is not confirmed")
			if !errors.Is(err, ErrPending) || f.record(handle).Unpushed != commit {
				t.Error(err)
			}
		case "remote branch":
			f.gone(handle, got, err, Branch(handle))
		default:
			f.gone(handle, got, err)
		}
	}
}

// A commit that only another name in the entry of the worktree has is work too.
func TestRetireNamed(t *testing.T) {
	t.Parallel()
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

// An interrupted retire on a previously published workspace is unresolved for
// every write and refuses Occupy, and holding the record lock does not wipe
// unresolved state on the view passed to callers or Settle.
func TestInterruptedRetirePublishedUnresolved(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	handle, _ := f.lane()
	f.edit(handle, func(r *record) {
		r.Publication = &Pending{Request: contract.PublishRequest{Snapshot: "snap", ExpectedTip: contract.TipAbsent}}
	})
	f.kill("recorded", handle)
	if got, err := Claim(f.state, "agent", testLabel, handle); err != nil || !got.Unresolved {
		t.Fatalf("claim: %+v %v", got, err)
	}
	for name, begin := range map[string]func(string, string, string, string, string) (*Publication, error){
		"publish": BeginPublication,
		"refresh": BeginRefresh,
		"forge":   BeginForgeWrite,
	} {
		if _, err := begin(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel, handle); !errors.Is(err, ErrPending) {
			t.Errorf("%s after interrupted retire: got %v, want ErrPending", name, err)
		}
	}
	if lock, _, err := Occupy(f.state, f.setup.WorkspaceDir, f.setup.Principal, handle); !errors.Is(err, ErrUnprepared) {
		if lock != nil {
			lock.Close()
		}
		t.Errorf("occupy after interrupted retire: got %v, want ErrUnprepared", err)
	}

	// An interrupted non-conflict merge refuses Occupy with ErrMerging, while
	// BeginRefresh receives a View that keeps Merge and Unpushed intact.
	merging, mergingDir := f.lane()
	commit := f.commit(mergingDir, "merged")
	f.edit(merging, func(r *record) {
		r.Merge = &Merging{Head: r.Base, Base: r.Base, Commit: commit}
		r.Unpushed = commit
	})
	if lock, _, err := Occupy(f.state, f.setup.WorkspaceDir, f.setup.Principal, merging); !errors.Is(err, ErrMerging) {
		if lock != nil {
			lock.Close()
		}
		t.Errorf("occupy during interrupted merge: got %v, want ErrMerging", err)
	}
	p, err := BeginRefresh(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel, merging)
	f.do(err)
	if p.View.entry.Merge == nil || p.View.entry.Unpushed != commit {
		t.Errorf("BeginRefresh cleared view state: merge=%+v unpushed=%q", p.View.entry.Merge, p.View.entry.Unpushed)
	}
	p.Close()

	// Unfinished publication: BeginPublication and Retire's Settle both receive
	// a View with Unresolved and Unpushed intact instead of self-locking.
	pub, pubDir := f.lane()
	pubCommit := f.commit(pubDir, "pub")
	f.edit(pub, func(r *record) {
		r.Unresolved = true
		r.Publication = &Pending{Commit: pubCommit, Parent: r.Base,
			Request: contract.PublishRequest{Snapshot: "snap", ExpectedTip: contract.TipAbsent}}
		r.Unpushed = pubCommit
	})
	p, err = BeginPublication(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel, pub)
	f.do(err)
	if !p.View.entry.Unresolved || p.View.entry.Unpushed != pubCommit {
		t.Errorf("BeginPublication cleared view state: unresolved=%v unpushed=%q", p.View.entry.Unresolved, p.View.entry.Unpushed)
	}
	p.Close()
	called := false
	_, err = Retire(t.Context(), f.git, f.setup, testLabel, pub, "", Guard{
		Settle: func(_ context.Context, p *Publication, _ string) error {
			called = true
			if !p.View.entry.Unresolved || p.View.entry.Unpushed != pubCommit {
				t.Errorf("Settle view state cleared: unresolved=%v unpushed=%q", p.View.entry.Unresolved, p.View.entry.Unpushed)
			}
			return nil
		},
		Pulls: func(context.Context) error { return nil },
	})
	if !called || !errors.Is(err, ErrPending) {
		t.Errorf("retire unfinished: called=%v err=%v", called, err)
	}
}

// What is kept stays written for the operator after the record is gone.
func TestRetireNote(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	handle, dir := f.lane()
	f.plain(dir, "branch", "task/kept", f.commit(dir, "kept"))
	var first []contract.Kept
	ctx := withHooks(t.Context(), hooks{step: func(now string) {
		if now == "recorded" {
			first = f.record(handle).Removal.Kept
		}
	}})
	got, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
	f.gone(handle, got, err, "task/kept")
	if !slices.Equal(first, got.Kept) {
		t.Error("the first record of the removal:", first)
	}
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

// snapshot is what a preview reports for a workspace without a remote branch.
func (f *retireFixture) snapshot(dir string) string {
	f.t.Helper()
	repo := gitcmd.Repo{Dir: filepath.Join(f.state, "clones", "sample.git"),
		GitDir: f.output(dir, "rev-parse", "--absolute-git-dir"), WorkTree: dir}
	state, err := Take(f.t.Context(), f.git, repo, contract.TipAbsent)
	f.do(err)
	return state.Snapshot
}

// dirty is a lane with work that is nowhere else.
func (f *retireFixture) dirty() (handle, dir, snapshot string) {
	f.t.Helper()
	handle, dir = f.lane()
	f.commit(dir, "only here")
	f.do(os.WriteFile(filepath.Join(dir, "new"), []byte("x"), 0o600))
	return handle, dir, f.snapshot(dir)
}

// discarded checks a removal with discard and returns the file of its archive.
func (f *retireFixture) discarded(handle string, got contract.Retired, err error, more ...contract.Kept) string {
	f.t.Helper()
	if err != nil || len(got.Kept) != 1+len(more) || got.Kept[0].Kind != contract.KeptArchive || !slices.Equal(got.Kept[1:], more) {
		f.t.Fatalf("got %+v, %v", got, err)
	}
	for _, name := range append(f.names(), f.hidden()...) {
		if strings.Contains(name, handle) {
			f.t.Error("left", name)
		}
	}
	file := filepath.Join(f.state, "archives", got.Kept[0].Name+".tar")
	if m := readManifest(f.t, file); m.Handle != handle {
		f.t.Error("manifest", m)
	}
	return file
}

func TestRetireDiscard(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	handle, dir, snapshot := f.dirty()
	head := f.output(dir, "rev-parse", "HEAD")
	got, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, snapshot, pulls(nil))
	file := f.discarded(handle, got, err)
	if m := readManifest(t, file); !slices.Equal(m.Commits, []string{head}) || m.Snapshot != snapshot {
		t.Error("manifest", m)
	}

	// A preview does not confirm what changed after it.
	handle, dir, snapshot = f.dirty()
	before := f.record(handle)
	f.do(os.WriteFile(filepath.Join(dir, "new"), []byte("changed"), 0o600))
	_, err = Retire(t.Context(), f.git, f.setup, testLabel, handle, snapshot, pulls(nil))
	f.whole(handle, before, err, ErrNotConfirmed.Error())

	// An ignored file is in no archive, so it stays in the workspace.
	f.do(os.WriteFile(filepath.Join(dir, "a.log"), []byte("x"), 0o600))
	_, err = Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
	f.whole(handle, before, err, "ignored files")
	f.do(os.Remove(filepath.Join(dir, "a.log")))

	merge := filepath.Join(f.output(dir, "rev-parse", "--absolute-git-dir"), "MERGE_HEAD")
	f.do(os.WriteFile(merge, []byte(f.output(dir, "rev-parse", "HEAD")+"\n"), 0o600))
	_, err = Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
	f.whole(handle, before, err, "a merge, rebase or pick")
	f.do(os.Remove(merge))

	refused := errors.New("the scan refuses")
	for want, change := range map[string]func(*Setup, *Guard){
		"larger than an archive": func(s *Setup, _ *Guard) { s.ArchiveLimit = 100 },
		refused.Error(): func(_ *Setup, g *Guard) {
			g.Scan = func(clone string, lock *os.File) Scan {
				if clone != filepath.Join(f.state, "clones", "sample.git") || lock == nil {
					t.Error("scan of", clone)
				}
				return func(context.Context, []hook.File, []string) error { return refused }
			}
		},
	} {
		setup, guard := f.setup, pulls(nil)
		change(&setup, &guard)
		_, err = Retire(t.Context(), f.git, setup, testLabel, handle, f.snapshot(dir), guard)
		f.whole(handle, before, err, want)
	}
	f.do(os.WriteFile(filepath.Join(dir, ".env"), []byte("x"), 0o600))
	_, err = Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
	f.whole(handle, before, err, "credential file")
	f.do(os.Remove(filepath.Join(dir, ".env")))

	// An archive that cannot be written.
	archives := filepath.Join(f.state, "archives")
	f.do(os.Rename(archives, archives+"-old"))
	f.do(os.WriteFile(archives, nil, 0o600))
	_, err = Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
	f.whole(handle, before, err, errArchive.Error())
	f.do(os.Remove(archives))

	// What changes after the archive stops the removal.
	for name, act := range map[string]func(){
		"a file": func() {
			f.do(os.WriteFile(filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing", "new"), []byte("late"), 0o600))
		},
		"a commit": func() {
			admin := filepath.Join(f.state, "clones", "sample.git", "worktrees", handle+".removing")
			commit := f.output(f.seed, "--git-dir="+admin, "commit-tree", "-p", "HEAD", "-m", "late", "HEAD^{tree}")
			f.plain(f.seed, "--git-dir="+admin, "update-ref", "refs/worktree/late", commit)
		},
	} {
		want := ErrNotConfirmed.Error()
		if name == "a commit" {
			want = errChanged.Error()
		}
		ctx := withHooks(t.Context(), hooks{step: func(now string) {
			if now == "saved" {
				act()
			}
		}})
		_, err = Retire(ctx, f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
		f.whole(handle, before, err, want)
		if _, noteErr := os.Stat(filepath.Join(f.state, "retired", handle+".json")); !errors.Is(noteErr, fs.ErrNotExist) {
			t.Errorf("%s: retired note written before re-check passed: %v", name, noteErr)
		}
	}
}

// discard accepts a publication that stays unfinished, and names its commit if
// the caller cannot see it at HEAD.
func TestRetireDiscardUnfinished(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	// Also a commit below a newer publication that has made none yet.
	for _, below := range []bool{false, true} {
		handle, dir := f.lane()
		commit := f.commit(dir, "not pushed")
		f.edit(handle, func(r *record) {
			r.Unresolved, r.Publication = true, &Pending{Commit: commit, Parent: r.Base,
				Request: contract.PublishRequest{Snapshot: "s", ExpectedTip: contract.TipAbsent}}
			if below {
				r.Publication = &Pending{Previous: r.Publication, Request: r.Publication.Request}
			}
		})
		// Only the record names it now.
		f.plain(dir, "reset", "--quiet", "--hard", "HEAD^")
		f.plain(dir, "reflog", "expire", "--expire=now", "--all")
		if !below {
			if _, err := f.retire(handle, nil); err != ErrPending {
				t.Fatal(err)
			}
		}
		got, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
		file := f.discarded(handle, got, err, contract.Kept{Kind: contract.KeptCommit, Name: commit})
		if m := readManifest(t, file); !slices.Equal(m.Commits, []string{commit}) {
			t.Error("manifest", m)
		}
	}
}

// A commit that only a refresh recorded is archived and named once.
func TestRetireDiscardRefreshed(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	for _, set := range []func(*record, string){
		func(r *record, commit string) { r.Unpushed = commit },
		func(r *record, commit string) { r.Unpushed, r.Refreshed = commit, commit },
	} {
		handle, dir := f.lane()
		commit := f.commit(dir, "merged")
		f.edit(handle, func(r *record) { set(r, commit) })
		f.plain(dir, "reset", "--quiet", "--hard", "HEAD^")
		f.plain(dir, "reflog", "expire", "--expire=now", "--all")
		f.plain(dir, "update-ref", "-d", "ORIG_HEAD")
		got, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
		file := f.discarded(handle, got, err, contract.Kept{Kind: contract.KeptCommit, Name: commit})
		if m := readManifest(t, file); !slices.Equal(m.Commits, []string{commit}) {
			t.Error("manifest", m)
		}
	}
}

// The age of an archive does not count while its removal is unfinished, and
// starts again when a repeat finishes it.
func TestRetireDiscardExpired(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	age := 30 * 24 * time.Hour
	past := time.Now().Add(-2 * age)
	archives := func() []string {
		files, err := filepath.Glob(filepath.Join(f.state, "archives", "*.tar"))
		f.do(err)
		return files
	}
	for _, at := range []string{"proven", "emptying"} {
		handle, _, snapshot := f.dirty()
		f.kill(at, handle, snapshot)
		saved := archives()
		f.do(os.Chtimes(saved[0], past, past))
		f.do(Expire(f.state, age)) // As each retire does first.
		got, err := f.retire(handle, nil)
		if file := f.discarded(handle, got, err); !slices.Equal(saved, []string{file}) {
			t.Fatal(at, saved, file)
		}
		f.do(Expire(f.state, age))
		if len(archives()) != 1 {
			t.Fatal(at, "expired after the repeat")
		}
		f.do(os.Remove(saved[0]))
	}

	// A record that cannot be read can name any archive.
	handle, _, snapshot := f.dirty()
	got, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, snapshot, pulls(nil))
	old := f.discarded(handle, got, err)
	f.do(os.Chtimes(old, past, past))
	damaged := filepath.Join(f.state, "workspaces", "damaged.json")
	f.do(os.WriteFile(damaged, []byte("{"), 0o600))
	if Expire(f.state, age) == nil || len(archives()) != 1 {
		t.Error("expired beside a damaged record")
	}
	f.do(os.Remove(damaged))
	f.do(os.Remove(old))

	// An archive that cannot be checked is not one that is gone.
	held, _, held2 := f.dirty()
	f.kill("proven", held, held2)
	store, aside := filepath.Join(f.state, "archives"), filepath.Join(f.state, "aside")
	f.do(os.Rename(store, aside))
	f.do(os.WriteFile(store, nil, 0o600))
	before := f.record(held)
	if _, err := f.retire(held, nil); !errors.Is(err, ErrUncertain) || !reflect.DeepEqual(f.record(held).Removal, before.Removal) {
		t.Error(err, f.record(held).Removal)
	}
	f.do(os.Remove(store))
	f.do(os.Rename(aside, store))
	got, err = f.retire(held, nil)
	f.do(os.Remove(f.discarded(held, got, err)))

	// An archive that is gone is not named: the removal decides again.
	handle, dir, snapshot := f.dirty()
	f.kill("proven", handle, snapshot)
	f.do(os.Remove(archives()[0]))
	got, err = Retire(t.Context(), f.git, f.setup, testLabel, handle, snapshot, pulls(nil))
	f.discarded(handle, got, err)
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) || len(archives()) != 1 {
		t.Error(err, archives())
	}
}

// A kill at any step leaves the work in the workspace or in a complete archive,
// and a repeat finishes.
func TestRetireDiscardAfterKill(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	for _, at := range []string{"recorded", "moved", "detached", "looked", "reading new", "written", "noted",
		"proven", "emptying", "emptied", "removed", "pruned", "gone"} {
		handle, dir, snapshot := f.dirty()
		f.kill(at, handle, snapshot)
		if at == "gone" {
			if _, err := f.retire(handle, nil); err != ErrUnknown {
				t.Error(at, err)
			}
		} else {
			// The repeat of the same request, which takes over what is left.
			got, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, snapshot, pulls(nil))
			f.discarded(handle, got, err)
		}
		found := 0
		files, err := filepath.Glob(filepath.Join(f.state, "archives", "*.tar"))
		f.do(err)
		for _, file := range files {
			if readManifest(t, file).Handle == handle {
				found++
			}
		}
		if _, err := os.Lstat(dir); found == 0 || !errors.Is(err, fs.ErrNotExist) {
			t.Error(at, "archives:", found, err)
		}
	}
}
