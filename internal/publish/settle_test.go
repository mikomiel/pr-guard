//go:build linux || darwin

package publish

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// journal is the pushFixture with a workspace and a stored record.
type journal struct {
	*pushFixture
	repo gitcmd.Repo
	req  contract.PublishRequest
	lock *store.Lock
}

type stored struct {
	P *workspace.Pending `json:"p,omitzero"`
}

func newJournal(t *testing.T) *journal {
	t.Helper()
	f := &journal{pushFixture: newPush(t)}
	work := filepath.Join(f.root, "work")
	f.git(f.clone, "worktree", "add", "--quiet", "--detach", work, f.base)
	f.repo = gitcmd.Repo{Dir: f.clone, GitDir: filepath.Join(f.clone, "worktrees", "work"), WorkTree: work}
	// "a" has a staged content that is not the one on disk, "n" is new.
	f.write("a", "staged\n")
	f.git(work, "add", "a")
	f.write("a", "new\n")
	f.write("n", "n\n")
	state, err := workspace.Take(t.Context(), f.d.Hooks.Git, f.repo, contract.TipAbsent)
	f.do(err)
	f.req = contract.PublishRequest{ExpectedTip: contract.TipAbsent, Snapshot: state.Snapshot,
		Paths: []string{"a", "n"}, Title: "Change files"}
	return f
}

func (f *journal) write(name, content string) {
	f.t.Helper()
	f.do(os.WriteFile(filepath.Join(f.repo.WorkTree, name), []byte(content), 0o600))
}

func openRecord(root string) (*store.Lock, error) {
	dir, err := store.Open(filepath.Join(root, "state"), "t")
	if err != nil {
		return nil, err
	}
	return dir.Lock("work")
}

// publish is what a backend does for a new publication.
func (f *journal) publish(ctx context.Context, below *workspace.Pending) error {
	entry := stored{Start(f.req, below)}
	save := func() error { return f.lock.Write(1, entry) }
	if err := save(); err != nil {
		return err
	}
	step("started")
	commit, err := Commit(ctx, f.d.Hooks.Git, f.repo, f.req, Identity{"Ada", "ada@example.com"},
		Identity{"Bot", "bot@example.com"}, f.lock.File(), func(parent, commit string, before map[string]string) error {
			entry.P.Parent, entry.P.Commit, entry.P.Before = parent, commit, before
			return save()
		})
	if err != nil {
		return err
	}
	step("committed")
	d := f.d
	d.Commit, d.Hooks.Keep = commit, f.lock.File()
	_, err = Push(ctx, d)
	step("pushed")
	return err
}

// settle runs Settle on the stored record, as before a write.
func (f *journal) settle() (Outcome, *workspace.Pending, error) {
	f.t.Helper()
	var entry stored
	dir, err := store.Open(filepath.Join(f.root, "state"), "t")
	f.do(err)
	f.do(dir.Read("work", 1, &entry))
	tip, _, err := f.d.read(f.t.Context())
	if err != nil {
		tip = ""
	}
	return Settle(f.t.Context(), f.repo, f.d, entry.P, tip)
}

func (f *journal) commits() string {
	f.t.Helper()
	return f.git(f.repo.WorkTree, "rev-list", "--count", f.base+"..HEAD")
}

const helperVar = "SETTLE_TEST_KILL"

// TestKilled is the process that TestSettleAfterKill starts and kills.
func TestKilled(t *testing.T) {
	when, root := os.Getenv(helperVar), os.Getenv("SETTLE_TEST_ROOT")
	if when == "" {
		t.Skip("only a helper process")
	}
	git, err := gitcmd.New(filepath.Join(root, "git"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := secret.Read(t.Context(), secret.Source{File: filepath.Join(root, "token")})
	if err != nil {
		t.Fatal(err)
	}
	clone, work := filepath.Join(root, "clone.git"), filepath.Join(root, "work")
	f := &journal{pushFixture: &pushFixture{t: t, root: root},
		repo: gitcmd.Repo{Dir: clone, GitDir: filepath.Join(clone, "worktrees", "work"), WorkTree: work},
		req: contract.PublishRequest{ExpectedTip: contract.TipAbsent, Snapshot: os.Getenv("SETTLE_TEST_SNAPSHOT"),
			Paths: []string{"a", "n"}, Title: "Change files"}}
	f.d = Delivery{Remote: workspace.Remote{Alias: "sample", URL: os.Getenv("SETTLE_TEST_URL"), Branch: "main", Token: token},
		Branch: "topic", Expected: contract.TipAbsent, Target: os.Getenv("SETTLE_TEST_BASE"), NoChecks: true}
	f.d.Hooks.Git, f.d.Hooks.Repo = git, clone
	if f.lock, err = openRecord(root); err != nil {
		t.Fatal(err)
	}
	step = func(now string) {
		if now == when {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	t.Fatal(f.publish(t.Context(), nil), "the process was not killed")
}

func TestSettleAfterKill(t *testing.T) {
	for _, test := range []struct {
		step   string
		want   Outcome
		locked bool // index.lock stays.
	}{
		{"started", NoCommit, false},
		{"hash", NoCommit, false},
		{"built", NoCommit, false},
		{"lock", NoCommit, false},
		{"ref", NoCommit, true},
		{"moved", Unpushed, true},
		{"indexed", Unpushed, false},
		{"committed", Unpushed, false},
		{"pushed", Pushed, false},
	} {
		t.Run(test.step, func(t *testing.T) {
			f := newJournal(t)
			helper := exec.Command(os.Args[0], "-test.run=^TestKilled$", "-test.v")
			helper.Env = append(os.Environ(), helperVar+"="+test.step, "SETTLE_TEST_ROOT="+f.root,
				"SETTLE_TEST_SNAPSHOT="+f.req.Snapshot, "SETTLE_TEST_URL="+f.d.Remote.URL, "SETTLE_TEST_BASE="+f.base)
			out, err := helper.CombinedOutput()
			if status, ok := helper.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
				t.Fatalf("not killed: %v %s", err, out)
			}
			lock := filepath.Join(f.repo.GitDir, "index.lock")
			if test.locked {
				// Settle and a new write report the lock and leave it.
				_, _, err := f.settle()
				if test.want == NoCommit {
					f.lock, _ = openRecord(f.root)
					err = f.publish(t.Context(), nil)
					f.lock.Close()
				}
				if _, gone := os.Lstat(lock); !errors.Is(err, gitcmd.ErrIndexLocked) || gone != nil {
					t.Fatalf("error %v, lock %v", err, gone)
				}
				f.do(os.Remove(lock)) // The operator does this.
			}
			got, p, err := f.settle()
			if got != test.want || err != nil || (p == nil) != (test.want == NoCommit) {
				t.Fatalf("outcome %v, record %v, error %v, want %v", got, p, err, test.want)
			}
			switch got {
			case NoCommit: // The same request goes on.
				f.lock, err = openRecord(f.root)
				f.do(err)
				f.do(f.publish(t.Context(), nil))
			case Unpushed:
				d := f.d
				d.Commit = p.Commit
				_, err := Push(t.Context(), d)
				f.do(err)
			}
			head := f.git(f.repo.WorkTree, "rev-parse", "HEAD")
			status := f.git(f.repo.WorkTree, "status", "--porcelain")
			content, err := os.ReadFile(filepath.Join(f.repo.WorkTree, "a"))
			if f.commits() != "1" || f.onServer("topic") != head || status != "" || string(content) != "new\n" || err != nil {
				t.Errorf("commits %s, remote %q, HEAD %q, status %q, a %q", f.commits(), f.onServer("topic"), head, status, content)
			}
		})
	}
}

// committedOnly leaves a commit that is not pushed.
func committedOnly(t *testing.T) *journal {
	t.Helper()
	f := newJournal(t)
	var err error
	f.lock, err = openRecord(f.root)
	f.do(err)
	at(t, "committed", func() { f.down.Store(true) })
	if err := f.publish(t.Context(), nil); err == nil {
		t.Fatal("pushed")
	}
	f.down.Store(false)
	return f
}

// The server takes the push, and neither its reply nor the read arrives.
func TestSettleLostReply(t *testing.T) {
	f := newJournal(t)
	var err error
	f.lock, err = openRecord(f.root)
	f.do(err)
	f.receive = func(w http.ResponseWriter, r *http.Request) {
		f.backend.ServeHTTP(httptest.NewRecorder(), r)
		f.down.Store(true)
		panic(http.ErrAbortHandler)
	}
	if err := f.publish(t.Context(), nil); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	if got, p, err := f.settle(); got != Unreadable || p == nil || err != nil {
		t.Errorf("down: %v %v %v", got, p, err)
	}
	f.down.Store(false)
	if got, p, err := f.settle(); got != Pushed || p.Request.Title != f.req.Title || err != nil {
		t.Errorf("%v %v %v", got, p, err)
	}
	// Below a newer commit, which the clone does not have.
	f.git(f.seed, "fetch", "--quiet", f.server, "topic")
	f.git(f.seed, "reset", "--quiet", "--hard", "FETCH_HEAD")
	newer := f.commit("b", "b\n")
	f.publishRef(newer)
	if got, _, err := f.settle(); got != Pushed || err != nil {
		t.Errorf("below: %v %v", got, err)
	}
	// A tip that the clone has needs no server. One was read that it does not
	// have, and then the fetch of its commits fails.
	_, p, err := f.settle()
	f.do(err)
	unfetched := f.commit("c", "c\n")
	f.publishRef(unfetched)
	f.down.Store(true)
	if got, _, err := Settle(t.Context(), f.repo, f.d, p, newer); got != Pushed || err != nil {
		t.Errorf("fetched before: %v %v", got, err)
	}
	if got, _, err := Settle(t.Context(), f.repo, f.d, p, unfetched); got != Unreadable || err != nil {
		t.Errorf("no fetch: %v %v", got, err)
	}
	f.down.Store(false)
	// Another commit that does not contain it.
	f.publishRef(f.git(f.seed, "commit-tree", "-m", "other", "-p", f.base, f.base+"^{tree}"))
	if got, _, err := f.settle(); got != Unpushed || err != nil {
		t.Errorf("other: %v %v", got, err)
	}
	if f.commits() != "1" || f.pushes.Load() != 1 {
		t.Errorf("commits %s, pushes %d", f.commits(), f.pushes.Load())
	}
}

// A fetch that is cut off can leave the new tip in the clone without its parents
// or its files. The next settling fetches what is missing.
func TestSettleAfterCutFetch(t *testing.T) {
	for _, arrived := range []int{2, 3} { // Some of the new commits, or every one.
		f := newJournal(t)
		var err error
		f.lock, err = openRecord(f.root)
		f.do(err)
		f.do(f.publish(t.Context(), nil))
		f.git(f.seed, "fetch", "--quiet", f.server, "topic")
		f.git(f.seed, "reset", "--quiet", "--hard", "FETCH_HEAD")
		commits := []string{f.commit("b", "b\n"), f.commit("c", "c\n"), f.commit("d", "d\n")}
		tip := commits[2]
		f.publishRef(tip)
		for _, id := range commits[3-arrived:] {
			name := filepath.Join("objects", id[:2], id[2:])
			object, err := os.ReadFile(filepath.Join(f.seed, ".git", name))
			f.do(err)
			f.do(os.MkdirAll(filepath.Dir(filepath.Join(f.clone, name)), 0o700))
			f.do(os.WriteFile(filepath.Join(f.clone, name), object, 0o400))
		}
		if got, _, err := f.settle(); got != Pushed || err != nil {
			t.Errorf("%d arrived: %v %v", arrived, got, err)
		}
		f.git(f.clone, "cat-file", "-e", tip+"^{tree}")
	}
}

func (f *journal) publishRef(id string) { f.t.Helper(); f.pushFixture.publish(id, "topic") }

func TestFetchMissingCommitAfterBranchMoved(t *testing.T) {
	f := newJournal(t)
	f.publishRef(f.base)
	missing := f.commit("only-seed", "x\n")
	if err := f.d.Fetch(t.Context(), missing); err == nil {
		t.Fatalf("Fetch(%s) succeeded when topic does not contain commit", missing)
	}
}

func TestSettleWorkspace(t *testing.T) {
	// A newer commit of the user on top is Unpushed, one that drops it is Unproven.
	f := committedOnly(t)
	work := f.repo.WorkTree
	f.git(work, "commit", "--quiet", "--allow-empty", "-m", "more")
	if got, _, err := f.settle(); got != Unpushed || err != nil {
		t.Errorf("on top: %v %v", got, err)
	}
	f.git(work, "reset", "--quiet", "--soft", f.git(work, "commit-tree", "-m", "other", "-p", f.base, f.base+"^{tree}"))
	if got, p, err := f.settle(); got != Unproven || p == nil || err != nil {
		t.Errorf("dropped: %v %v %v", got, p, err)
	}
	// The remote decides first: here it cannot be read, and then it has the
	// commit below a newer one.
	f.down.Store(true)
	if got, p, err := f.settle(); got != Unreadable || p == nil || err != nil {
		t.Errorf("dropped, no remote: %v %v %v", got, p, err)
	}
	f.down.Store(false)
	recorded := f.git(work, "rev-parse", "HEAD@{2}")
	f.git(work, "push", "--quiet", f.server, f.git(work, "commit-tree", "-m", "newer", "-p", recorded, recorded+"^{tree}")+":refs/heads/topic")
	if got, p, err := f.settle(); got != Pushed || p == nil || p.Commit != recorded || err != nil {
		t.Errorf("dropped, pushed: %v %v %v", got, p, err)
	}

	// A later publication that made no commit gives way to the one below it.
	f = committedOnly(t)
	_, below, err := f.settle()
	f.do(err)
	f.do(f.lock.Write(1, stored{Start(f.req, Start(f.req, below))}))
	if p := Start(f.req, Start(f.req, below)); !reflect.DeepEqual(p.Previous, below) {
		t.Error("the record grows, or loses the commit below:", p.Previous)
	}
	f.do(f.lock.Write(1, stored{Start(f.req, below)}))
	if got, p, err := f.settle(); got != Unpushed || !reflect.DeepEqual(p, below) || err != nil {
		t.Errorf("below: %v %v %v", got, p, err)
	}
}

// Settle finishes the index, and leaves files and later changes of the user.
func TestSettleIndex(t *testing.T) {
	f := newJournal(t)
	var err error
	f.lock, err = openRecord(f.root)
	f.do(err)
	// As a process that was killed there, but index.lock is gone.
	at(t, "moved", func() { panic("stopped") })
	func() {
		defer func() { recover() }()
		f.publish(t.Context(), nil)
	}()
	if _, err := os.Lstat(filepath.Join(f.repo.GitDir, "index.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("index.lock", err)
	}
	f.write("a", "later\n")
	f.write("n", "staged later\n")
	f.git(f.repo.WorkTree, "add", "n")
	// An error holds no path.
	index := filepath.Join(f.repo.GitDir, "index")
	f.do(os.Rename(index, index+".aside"))
	if got, _, err := f.settle(); got != Unproven || err == nil || strings.Contains(err.Error(), f.root) {
		t.Fatalf("no index: %v %v", got, err)
	}
	f.do(os.Rename(index+".aside", index))
	merge := filepath.Join(f.repo.GitDir, "MERGE_HEAD")
	f.do(os.WriteFile(merge, []byte(f.base+"\n"), 0o600))
	if got, p, err := f.settle(); got != Unproven || p.Before == nil || err == nil {
		t.Fatalf("in a merge: %v %v %v", got, p, err)
	}
	f.do(os.Remove(merge))
	got, p, err := f.settle()
	if got != Unpushed || p.Before != nil || err != nil {
		t.Fatalf("%v %v %v", got, p, err)
	}
	if status := f.git(f.repo.WorkTree, "status", "--porcelain"); status != "M a\nM  n" {
		t.Errorf("status %q", status)
	}
}

// A change of the index after a successful Commit stays, also one that gives an
// entry from before the commit.
func TestSettleLaterStaging(t *testing.T) {
	f := committedOnly(t)
	f.git(f.repo.WorkTree, "rm", "--quiet", "n")
	_, _, err := f.settle()
	f.do(err)
	if status := f.git(f.repo.WorkTree, "status", "--porcelain"); status != "D  n" {
		t.Errorf("status %q", status)
	}
}

// userCommit puts a commit of the user on HEAD and leaves the index.
func (f *journal) userCommit() {
	f.t.Helper()
	work := f.repo.WorkTree
	f.git(work, "update-ref", "HEAD", f.git(work, "commit-tree", "-m", "mine", "-p", "HEAD", "HEAD^{tree}"))
}

// A commit that HEAD never had is taken out of the record.
func TestSettleNotMoved(t *testing.T) {
	for _, stacked := range []bool{false, true} {
		var f *journal
		var below *workspace.Pending
		want := NoCommit
		if stacked {
			var err error
			f = committedOnly(t)
			_, below, err = f.settle()
			f.do(err)
			f.write("a", "newer\n")
			state, err := workspace.Take(t.Context(), f.d.Hooks.Git, f.repo, contract.TipAbsent)
			f.do(err)
			f.req.Snapshot, f.req.Paths, want = state.Snapshot, []string{"a"}, Unpushed
		} else {
			var err error
			f = newJournal(t)
			f.lock, err = openRecord(f.root)
			f.do(err)
		}
		at(t, "lock", f.userCommit)
		if err := f.publish(t.Context(), below); !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
		if got, p, err := f.settle(); got != want || !reflect.DeepEqual(p, below) || err != nil {
			t.Errorf("stacked %v: %v %v %v", stacked, got, p, err)
		}
	}
}

// indexBehind leaves HEAD at the commit and the old index, without index.lock.
func indexBehind(t *testing.T, f *journal) {
	t.Helper()
	var err error
	f.lock, err = openRecord(f.root)
	f.do(err)
	at(t, "moved", func() { panic("stopped") })
	defer func() { recover() }()
	f.publish(t.Context(), nil)
}

// HEAD that moves before Settle has the lock leaves the index alone.
func TestSettleHeadMoves(t *testing.T) {
	f := newJournal(t)
	indexBehind(t, f)
	at(t, "finish", func() { f.git(f.repo.WorkTree, "reset", "--quiet", "--hard", f.base) })
	if got, p, err := f.settle(); got != Unproven || p == nil || err != ErrStale {
		t.Fatalf("%v %v %v", got, p, err)
	}
	if staged := f.git(f.repo.WorkTree, "diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("staged %q", staged)
	}
}

// An entry of the user that is in the way of a path stays.
func TestSettleInTheWay(t *testing.T) {
	f := newJournal(t)
	work := f.repo.WorkTree
	d := filepath.Join(work, "d")
	f.do(os.Mkdir(d, 0o700))
	f.write("d/x", "x\n")
	f.git(work, "add", "d/x")
	f.git(work, "commit", "--quiet", "-m", "directory", "--", "d/x")
	f.do(os.RemoveAll(d))
	f.write("d", "file\n")
	state, err := workspace.Take(t.Context(), f.d.Hooks.Git, f.repo, contract.TipAbsent)
	f.do(err)
	f.req.Snapshot, f.req.Paths = state.Snapshot, []string{"a", "d", "d/x", "n"}
	indexBehind(t, f)
	f.do(os.Remove(d))
	f.do(os.Mkdir(d, 0o700))
	f.write("d/y", "y\n")
	f.git(work, "add", "d/y")
	if got, _, err := f.settle(); got != Unpushed || err != nil {
		t.Fatal(got, err)
	}
	if files := f.git(work, "ls-files", "d"); files != "d/y" {
		t.Errorf("files %q", files)
	}
}

// The remote tip proves the commit, also if HEAD is its parent again.
func TestSettlePushedThenReset(t *testing.T) {
	f := newJournal(t)
	var err error
	f.lock, err = openRecord(f.root)
	f.do(err)
	f.do(f.publish(t.Context(), nil))
	f.git(f.repo.WorkTree, "reset", "--quiet", "--soft", f.base)
	check := func(name string, want Outcome) {
		t.Helper()
		got, p, err := f.settle()
		if got != want || (p == nil) != (want == NoCommit) || p != nil && p.Request.Title != f.req.Title || err != nil {
			t.Errorf("%s: %v %v %v", name, got, p, err)
		}
	}
	check("the tip", Pushed)
	f.down.Store(true)
	check("no remote", Unreadable)
	f.down.Store(false)
	// Below a newer commit of another person.
	f.git(f.seed, "fetch", "--quiet", f.server, "topic")
	f.git(f.seed, "reset", "--quiet", "--hard", "FETCH_HEAD")
	f.publishRef(f.commit("b", "b\n"))
	check("below", Pushed)
	f.publishRef(f.git(f.seed, "commit-tree", "-m", "other", "-p", f.base, f.base+"^{tree}"))
	check("another commit", NoCommit)
}

// Git holds the lock of the record while it moves HEAD.
func TestCommitKeepsLock(t *testing.T) {
	f := newJournal(t)
	var err error
	f.lock, err = openRecord(f.root)
	f.do(err)
	f.do(f.publish(t.Context(), nil))
	log, err := os.ReadFile(f.log)
	f.do(err)
	for line := range strings.Lines(string(log)) {
		if strings.Contains(line, " update-ref ") && !strings.HasPrefix(line, "kept ") {
			t.Errorf("not kept: %s", line)
		}
	}
	if !strings.Contains(string(log), " update-ref ") {
		t.Error("no update-ref")
	}
}

// HEAD does not move if the commit cannot be stored.
func TestCommitNotStored(t *testing.T) {
	f := newJournal(t)
	full := errors.New("full")
	commit, err := Commit(t.Context(), f.d.Hooks.Git, f.repo, f.req, Identity{"Ada", "ada@example.com"},
		Identity{"Bot", "bot@example.com"}, nil, func(string, string, map[string]string) error { return full })
	if commit != "" || err != full || f.commits() != "0" {
		t.Errorf("commit %q, error %v", commit, err)
	}
	// After the index, a failed store stops the publication.
	calls := 0
	commit, err = Commit(t.Context(), f.d.Hooks.Git, f.repo, f.req, Identity{"Ada", "ada@example.com"},
		Identity{"Bot", "bot@example.com"}, nil, func(string, string, map[string]string) error {
			if calls++; calls > 1 {
				return full
			}
			return nil
		})
	if commit == "" || err != full {
		t.Errorf("after the index: commit %q, error %v", commit, err)
	}
}
