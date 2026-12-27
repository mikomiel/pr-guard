//go:build linux || darwin

package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

const testLabel = "synthetic-label"

type createFixture struct {
	*forgeFixture
	setup  Setup
	marker string // A shim writes it when it reaches its point.
}

func newCreate(t *testing.T) *createFixture {
	t.Helper()
	f := newForge(t)
	f.do(os.WriteFile(filepath.Join(f.seed, "note"), []byte("hello\n"), 0600))
	f.plain(f.seed, "add", "note")
	f.push()
	root := filepath.Dir(f.state)
	return &createFixture{f, Setup{StateDir: f.state, WorkspaceDir: filepath.Join(root, "workspaces"),
		Principal: "agent", Remote: f.remote, MaxWorkspaces: 20}, filepath.Join(root, "marker")}
}

func (f *createFixture) create(ctx context.Context, base string) (string, error) {
	got, err := Create(ctx, f.git, f.setup, testLabel, base)
	return got.Handle, err
}

// shim replaces Git. For "worktree add" it runs script, in which $git is the
// real Git, "$@" its arguments and $path the new directory.
func (f *createFixture) shim(script string) {
	f.t.Helper()
	bin, err := exec.LookPath("git")
	f.do(err)
	shim := filepath.Join(filepath.Dir(f.state), "shim")
	f.do(os.WriteFile(shim, []byte("#!/bin/sh\ngit='"+bin+"'\nmarker='"+f.marker+"'\n"+
		"case \"$*\" in *' worktree add '*) for a; do path=$last; last=$a; done\n"+script+";; esac\nexec $git \"$@\"\n"), 0700))
	f.git, err = gitcmd.New(shim)
	f.do(err)
}

// names lists the workspaces, the records and the worktrees of the clone.
func (f *createFixture) names() (all []string) {
	f.t.Helper()
	for _, pattern := range []string{f.setup.WorkspaceDir + "/*", f.state + "/workspaces/*.json", f.state + "/clones/sample.git/worktrees/*"} {
		found, err := filepath.Glob(pattern)
		f.do(err)
		all = append(all, found...)
	}
	return all
}

func (f *createFixture) record(handle string) (got record) {
	f.t.Helper()
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	f.do(records.Read(handle, recordVersion, &got))
	return got
}

// refused checks a Create that fails, and that its error tells nothing private.
func (f *createFixture) refused(ctx context.Context, base string, want error) {
	f.t.Helper()
	handle, err := f.create(ctx, base)
	if handle != "" || !errors.Is(err, want) {
		f.t.Fatalf("got %q, %v, want %v", handle, err, want)
	}
	for _, private := range []string{testToken, testHeader, "127.0.0.1", filepath.Dir(f.state)} {
		if strings.Contains(err.Error(), private) {
			f.t.Fatalf("the error holds private text: %v", err)
		}
	}
}

// waitMarker returns what a shim wrote.
func (f *createFixture) waitMarker() string {
	for range 3000 {
		if content, err := os.ReadFile(f.marker); err == nil && strings.HasSuffix(string(content), "\n") {
			return strings.TrimSpace(string(content))
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Error("the shim did not reach its point")
	return ""
}

func TestCreate(t *testing.T) {
	f := newCreate(t)
	// A mask that lets others in is made stricter.
	defer syscall.Umask(syscall.Umask(0))
	tip := f.output(f.seed, "rev-parse", "main")
	start := time.Now()
	got, err := Create(t.Context(), f.git, f.setup, testLabel, tip)
	f.do(err)
	path := filepath.Join(f.setup.WorkspaceDir, got.Handle)
	// A random name does not show how many workspaces others have.
	if got.Repository != "sample" || got.Base != tip || got.Path != path || !regexp.MustCompile(`^work-[a-z2-7]{26}$`).MatchString(got.Handle) {
		t.Fatalf("got %+v", got)
	}
	content, err := os.ReadFile(filepath.Join(path, "note"))
	if err != nil || string(content) != "hello\n" || f.output(path, "rev-parse", "HEAD") != tip ||
		f.output(path, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" || f.output(path, "status", "--porcelain") != "" {
		t.Errorf("the worktree: %q, %v", content, err)
	}
	f.do(filepath.WalkDir(f.setup.WorkspaceDir, func(path string, entry fs.DirEntry, err error) error {
		f.do(err)
		if info, err := entry.Info(); err != nil || entry.Type() != fs.ModeSymlink && info.Mode().Perm()&0o077 != 0 {
			t.Error("others have access", path, err)
		}
		return nil
	}))
	rec := f.record(got.Handle)
	link, err := os.ReadFile(filepath.Join(path, ".git"))
	f.do(err)
	info, err := os.Lstat(path)
	f.do(err)
	if rec.Principal != "agent" || rec.Holder != testLabel || rec.Repository != "sample" || rec.Base != tip ||
		rec.Unresolved || rec.TakenOver || rec.Link != string(link) || rec.Inode != inode(info) || rec.Inode == 0 ||
		rec.Created.Before(start.UTC().Add(-time.Second)) || !rec.LeaseEnd.After(rec.Created.Add(leaseTime)) ||
		rec.LeaseEnd.After(time.Now().Add(leaseTime)) {
		t.Errorf("record = %+v", rec)
	}
	// Without a base, the tip of now is used, and the first workspace stays.
	next := f.push()
	second, err := Create(t.Context(), f.git, f.setup, testLabel, "")
	f.do(err)
	if second.Base != next || second.Handle == got.Handle || f.output(path, "rev-parse", "HEAD") != tip {
		t.Errorf("second = %+v", second)
	}
	// An edit and its stage stay in one workspace.
	f.do(os.WriteFile(filepath.Join(path, "note"), []byte("edited\n"), 0o600))
	f.output(path, "add", "note")
	if f.output(second.Path, "show", ":note") != "hello" || f.output(second.Path, "status", "--porcelain") != "" {
		t.Error("the workspaces share files or an index")
	}
}

func TestCreateRefused(t *testing.T) {
	f := newCreate(t)
	old := f.output(f.seed, "rev-parse", "main")
	f.push()
	f.refused(t.Context(), old, ErrStaleBase)
	f.refused(t.Context(), "0123456789012345678901234567890123456789", ErrStaleBase)
	for _, principal := range []string{"", "Not an alias"} {
		f.setup.Principal = principal
		f.refused(t.Context(), "", ErrUnavailable)
	}
	f.setup.Principal = "agent"
	if _, err := Create(t.Context(), f.git, f.setup, "", ""); err != ErrUnavailable {
		t.Errorf("no label: %v", err)
	}
	f.fail.Store(true)
	f.refused(t.Context(), "", ErrUnavailable)
	f.fail.Store(false)
	f.push("--amend", "-m", "other")
	handle, err := f.create(t.Context(), old) // Comes before the stale base.
	var rewritten *RewrittenError
	if handle != "" || !errors.As(err, &rewritten) {
		t.Errorf("rewritten: %v", err)
	}
	if names := f.names(); names != nil {
		t.Errorf("left: %v", names)
	}
}

func TestCreateLimit(t *testing.T) {
	f := newCreate(t)
	f.setup.MaxWorkspaces = 2
	defer func(old func() string) { newHandle = old }(newHandle)
	random := newHandle
	// Called between the count and the record: without a lock, all would count none.
	newHandle = func() string { time.Sleep(500 * time.Millisecond); return random() }
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range cap(errs) {
		wg.Go(func() {
			_, err := f.create(t.Context(), "")
			errs <- err
		})
	}
	wg.Wait()
	made := 0
	for range cap(errs) {
		if err := <-errs; err == nil {
			made++
		} else if !errors.Is(err, ErrLimit) {
			t.Error(err)
		}
	}
	if made != 2 || len(f.names()) != 6 {
		t.Errorf("made %d: %v", made, f.names())
	}
	// A full repository is refused without a fetch.
	f.fail.Store(true)
	f.refused(t.Context(), "", ErrLimit)
	f.fail.Store(false)
	// Another repository has its own limit.
	f.setup.Remote.Alias = "other"
	if _, err := f.create(t.Context(), ""); err != nil {
		t.Error(err)
	}
}

func TestCreateDamagedRecord(t *testing.T) {
	f := newCreate(t)
	handle, err := f.create(t.Context(), "")
	f.do(err)
	before := f.names()
	damaged := filepath.Join(f.state, "workspaces", "work-damaged.json")
	for _, content := range []string{"{", `{"version":2,"data":{"repository":"sample"}}`, `{"version":1,"data":{}}`} {
		f.do(os.WriteFile(damaged, []byte(content), 0600))
		f.refused(t.Context(), "", ErrUnavailable)
	}
	f.do(os.Remove(damaged))
	if !slices.Equal(before, f.names()) || f.record(handle).Unresolved {
		t.Errorf("changed: %v", f.names())
	}
}

func TestCreateKeepsWhatExisted(t *testing.T) {
	f := newCreate(t)
	_, err := f.create(t.Context(), "")
	f.do(err)
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep")
	f.do(os.WriteFile(keep, nil, 0600))
	dir := filepath.Join(f.setup.WorkspaceDir, "work-dir")
	f.do(os.Mkdir(dir, 0700))
	f.do(os.Symlink(outside, filepath.Join(f.setup.WorkspaceDir, "work-link")))
	admin := filepath.Join(f.state, "clones", "sample.git", "worktrees", "work-admin")
	f.do(os.Mkdir(admin, 0700))
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	lock, err := records.Lock("work-used")
	f.do(err)
	f.do(lock.Close())

	defer func(old func() string) { newHandle = old }(newHandle)
	before := f.names()
	for taken, want := range map[string]error{"work-dir": errDirectory, "work-link": errDirectory,
		"work-admin": errWorktree, "work-used": store.ErrTaken} {
		newHandle = func() string { return taken }
		f.refused(t.Context(), "", want)
	}
	if !slices.Equal(before, f.names()) {
		t.Errorf("changed: %v", f.names())
	}
	for _, path := range []string{keep, dir, admin} {
		if _, err := os.Lstat(path); err != nil {
			t.Error(err)
		}
	}
}

// The tip is the one of after the wait for another request of the repository.
func TestCreateTipAfterWait(t *testing.T) {
	f := newCreate(t)
	locks, err := store.Open(f.state, "repositories")
	f.do(err)
	defer locks.Close()
	for _, explicit := range []bool{false, true} {
		turn, err := locks.Lock("sample")
		f.do(err)
		base := ""
		if explicit {
			base = f.output(f.seed, "rev-parse", "main")
		}
		var got contract.Prepared
		done := make(chan error)
		go func() {
			var err error
			got, err = Create(t.Context(), f.git, f.setup, testLabel, base)
			done <- err
		}()
		time.Sleep(2 * time.Second) // Long enough for a fetch that does not wait.
		tip := f.push()
		f.do(turn.Close())
		switch err := <-done; {
		case explicit && !errors.Is(err, ErrStaleBase):
			t.Error("explicit base:", err)
		case !explicit && (err != nil || got.Base != tip):
			t.Error("no base:", got.Base, err)
		}
	}
}

func TestCreateWorkspaceDirUnusable(t *testing.T) {
	f := newCreate(t)
	f.setup.WorkspaceDir = filepath.Join(f.setup.WorkspaceDir, "missing", "workspaces")
	f.refused(t.Context(), "", errWorkspaceDir)
}

// A removal that fails after it deleted the record leaves an unresolved one.
func TestCreateRemovalFails(t *testing.T) {
	f := newCreate(t)
	defer func(old func(*store.Lock) error) { removeRecord = old }(removeRecord)
	removeRecord = func(l *store.Lock) error { return errors.Join(l.Remove(), errors.New("sync failed")) }
	f.shim("exit 1")
	f.refused(t.Context(), "", ErrUnresolved)
	records, err := filepath.Glob(f.state + "/workspaces/*.json")
	f.do(err)
	if len(records) != 1 || !f.record(strings.TrimSuffix(filepath.Base(records[0]), ".json")).Unresolved {
		t.Errorf("records: %v", records)
	}
}

func TestCreateRemovesAfterFailure(t *testing.T) {
	f := newCreate(t)
	first, err := f.create(t.Context(), "")
	f.do(err)
	before, rec := f.names(), f.record(first)
	unchanged := func(name string) {
		t.Helper()
		if !slices.Equal(before, f.names()) || f.record(first) != rec {
			t.Errorf("%s: left %v", name, f.names())
		}
	}

	f.shim("exit 1")
	f.refused(t.Context(), "", errWorktree)
	unchanged("Git fails at once")
	f.shim("$git \"$@\" || exit 2; echo done >$marker; exit 1")
	f.refused(t.Context(), "", errWorktree)
	f.waitMarker()
	unchanged("Git fails after its work")
	f.shim("$git \"$@\"; rm $path/.git; exit 0")
	f.refused(t.Context(), "", errWorktree)
	unchanged("no .git file")

	f.do(os.Remove(f.marker))
	f.shim("$git \"$@\" || exit 2; echo done >$marker; exec sleep 60")
	ctx, cancel := context.WithCancel(t.Context())
	go func() { f.waitMarker(); cancel() }()
	f.refused(ctx, "", context.Canceled)
	unchanged("canceled")

	defer func(limit time.Duration) { createLimit = limit }(createLimit)
	createLimit = 3 * time.Second
	f.refused(t.Context(), "", context.DeadlineExceeded)
	unchanged("time limit")

	// The limit covers the whole request, also the wait for another one.
	locks, err := store.Open(f.state, "repositories")
	f.do(err)
	defer locks.Close()
	turn, err := locks.Lock("sample")
	f.do(err)
	defer turn.Close()
	ctx, cancel = context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f.refused(ctx, "", context.DeadlineExceeded)
	if ctx.Err() != nil {
		t.Error("only the caller ended the wait")
	}
	unchanged("time limit while waiting")
}

// What has the name after Git is not removed, and a link is not followed.
func TestCreateUnresolved(t *testing.T) {
	f := newCreate(t)
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep")
	f.do(os.WriteFile(keep, nil, 0600))
	f.shim("$git \"$@\"; mv $path $path.moved; ln -s '" + outside + "' $path; echo $path >$marker; exit 1")
	f.refused(t.Context(), "", ErrUnresolved)
	path := f.waitMarker()
	if target, err := os.Readlink(path); err != nil || target != outside {
		t.Errorf("the link: %q, %v", target, err)
	}
	for _, path := range []string{keep, path + ".moved/note"} {
		if _, err := os.Lstat(path); err != nil {
			t.Error(err)
		}
	}
	if !f.record(filepath.Base(path)).Unresolved {
		t.Error("the record is not unresolved")
	}
}

// The test binary is the process that is killed while Git makes the worktree.
func TestCreateKilled(t *testing.T) {
	if state := os.Getenv("WORKSPACE_TEST_CREATE"); state != "" {
		f := newCreate(t)
		f.setup.StateDir, f.setup.WorkspaceDir = state, os.Getenv("WORKSPACE_TEST_DIR")
		f.marker = os.Getenv("WORKSPACE_TEST_MARKER")
		f.shim("echo $$ $path >$marker; exec sleep 60")
		f.create(t.Context(), "")
		t.Fatal("Create ended")
	}
	f := newCreate(t)
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCreateKilled$")
	child.Env = append(os.Environ(), "WORKSPACE_TEST_CREATE="+f.state, "WORKSPACE_TEST_DIR="+f.setup.WorkspaceDir,
		"WORKSPACE_TEST_MARKER="+f.marker, "TMPDIR="+t.TempDir()) // A killed test leaves its directory.
	f.do(child.Start())
	fields := strings.Fields(f.waitMarker())
	f.do(child.Process.Kill())
	child.Wait()
	if len(fields) != 2 {
		t.Fatal(fields)
	}
	pid, err := strconv.Atoi(fields[0])
	f.do(err)
	defer syscall.Kill(pid, syscall.SIGKILL) // The shim of this test.

	handle := filepath.Base(fields[1])
	if rec := f.record(handle); !rec.Unresolved || rec.Holder != testLabel || rec.Repository != "sample" || rec.Link != "" {
		t.Errorf("record = %+v", rec)
	}
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	// The running write is not reported as unresolved.
	listed := func(unresolved bool) {
		t.Helper()
		lanes, err := Lanes(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel)
		if err != nil || len(lanes) != 1 || lanes[0].Handle != handle || lanes[0].Unresolved != unresolved || lanes[0].Path != "" {
			t.Errorf("lanes: %+v, %v", lanes, err)
		}
	}
	listed(false)
	if _, err := Claim(f.state, f.setup.Principal, testLabel, handle); err != store.ErrBusy {
		t.Errorf("claim: %v", err)
	}
	// Git still holds the lock of the workspace.
	if _, err := records.Lock(handle); !errors.Is(err, store.ErrBusy) {
		t.Errorf("lock: %v", err)
	}
	f.do(syscall.Kill(pid, syscall.SIGKILL))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	lock, err := waitLock(ctx, records, handle)
	f.do(err)
	f.do(lock.Close())
	// The preparation that was cut off is listed and can be claimed.
	listed(true)
	if got, err := Claim(f.state, f.setup.Principal, testLabel, handle); err != nil || !got.Unresolved {
		t.Errorf("claim: %+v, %v", got, err)
	}
	// The unresolved record counts against the limit.
	f.setup.MaxWorkspaces = 1
	f.refused(t.Context(), "", ErrLimit)
}

func TestCloneURL(t *testing.T) {
	for _, base := range []string{"https://forge.example/git", "https://forge.example/git/"} {
		if got := CloneURL(base, "owner/name"); got != "https://forge.example/git/owner/name.git" {
			t.Error(got)
		}
	}
}

// A damaged record of a publication refuses writes and is not overwritten.
func TestDamagedPublication(t *testing.T) {
	f := newCreate(t)
	handle, err := f.create(t.Context(), "")
	f.do(err)
	entry := f.record(handle)
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	lock, err := records.Lock(handle)
	f.do(err)
	entry.Publication = &Pending{Request: contract.PublishRequest{ExpectedTip: "absent", Snapshot: "s"}}
	f.do(lock.Write(recordVersion, entry))
	f.do(lock.Close())
	if _, err := Claim(f.state, "agent", testLabel, handle); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(f.state, "workspaces", handle+".json")
	good, err := os.ReadFile(file)
	f.do(err)
	for name, change := range map[string][2]string{
		"no snapshot":           {`"snapshot":"s"`, `"snapshot":""`},
		"no expected tip":       {`"expected_tip":"absent"`, `"expected_tip":""`},
		"commit without parent": {`"publication":{`, `"publication":{"commit":"` + entry.Base + `",`},
		"names, not commits":    {`"publication":{`, `"publication":{"commit":"HEAD","parent":"HEAD",`},
		"damaged below":         {`"publication":{`, `"publication":{"previous":{"request":{}},`},
		"unknown field":         {`"publication":{`, `"publication":{"x":1,`},
		"pull request, no head": {`"publication":{`, `"pull_request":1,"publication":{`},
		"head, no pull request": {`"publication":{`, `"head":"` + strings.Repeat("a", 40) + `","publication":{`},
	} {
		damaged := strings.Replace(string(good), change[0], change[1], 1)
		f.do(os.WriteFile(file, []byte(damaged), 0o600))
		_, err := Claim(f.state, "agent", testLabel, handle)
		if after, _ := os.ReadFile(file); damaged == string(good) || err == nil || string(after) != damaged {
			t.Errorf("%s: error %v", name, err)
		}
	}
}
