//go:build linux || darwin

package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

// Each kind of conflict, with a clean change of each kind beside it.
var (
	holdBase = layout{"text": "1\n", "binary": "\x00base", "theyRemove": "1\n", "weRemove": "1\n",
		"typed": "1\n", "placed": "1\n", "clean": "1\n", "gone": "1\n", ".gitignore": "ign\n"}
	holdOurs = layout{"text": "ours\n", "binary": "\x00ours", "theyRemove": "ours\n", "weRemove": "",
		"typed": "ours\n", "placed": "ours\n", "both": "ours\n"}
	holdTheirs = layout{"text": "theirs\n", "binary": "\x00theirs", "theyRemove": "", "weRemove": "theirs\n",
		"typed": "theirs\n", "placed": "", "placed/below": "new\n", "both": "theirs\n",
		"clean": "2\n", "gone": "", "added": "new\n"}
)

func heldMerge(t *testing.T) *mergeFixture {
	t.Helper()
	return newMerge(t, holdBase, holdOurs, holdTheirs)
}

// hold plans the merge of the target and holds it.
func (f *mergeFixture) hold(ctx context.Context) (Merging, error) {
	f.t.Helper()
	p := f.begin()
	defer p.Close()
	m, err := p.PlanMerge(ctx, f.git, f.head, f.head, f.target, mergeEnv)
	if err != nil {
		return m, err
	}
	if !m.Waiting() {
		f.t.Fatal("the merge has no conflict:", m.Commit)
	}
	return m, p.Merge(ctx, f.git, m)
}

func (f *mergeFixture) held() Merging {
	f.t.Helper()
	m, err := f.hold(f.t.Context())
	f.do(err)
	return m
}

func (f *mergeFixture) abort() error {
	f.t.Helper()
	return f.abortCtx(f.t.Context())
}

func (f *mergeFixture) abortCtx(ctx context.Context) error {
	f.t.Helper()
	p := f.begin()
	defer p.Close()
	return p.Abort(ctx, f.git)
}

// killed stops act at a step, as a kill would. Kept for unconverted serial tests.
func (f *mergeFixture) killed(step string, act func()) {
	f.t.Helper()
	old := mergeStep
	defer func() {
		mergeStep = old
		if recover() != step {
			f.t.Fatal("did not stop at", step)
		}
	}()
	mergeStep = func(now string) {
		if now == step {
			panic(step)
		}
	}
	act()
}

// killedCtx stops act at a step using a context-scoped mergeStep hook.
func (f *mergeFixture) killedCtx(step string, act func(context.Context)) {
	f.t.Helper()
	defer func() {
		if recover() != step {
			f.t.Fatal("did not stop at", step)
		}
	}()
	ctx := withHooks(f.t.Context(), hooks{mergeStep: func(now string) {
		if now == step {
			panic(step)
		}
	}})
	act(ctx)
}

func (f *mergeFixture) ref() string {
	f.t.Helper()
	return f.output(f.dir, "for-each-ref", "refs/pr-guard/merge", "refs/pr-guard/commit")
}

// aborted checks that nothing of the merge is left.
func (f *mergeFixture) aborted(before string) {
	f.t.Helper()
	if now := f.all(); now != before {
		f.t.Errorf("after abort:\n%s\nwant:\n%s", now, before)
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "placed")); err != nil || f.ref() != "" {
		f.t.Error("left:", err, f.ref())
	}
	f.open(false)
}

func (f *mergeFixture) stages() string {
	f.t.Helper()
	return f.output(f.dir, "ls-files", "--unmerged")
}

func TestHoldAndAbort(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	f.put(f.dir, layout{"ign": "local\n"})
	before := f.all()
	m := f.held()
	want := []string{"binary", "both", "placed~" + f.head, "text", "theyRemove", "typed", "weRemove"}
	if !slices.Equal(m.Conflicts, want) {
		t.Errorf("conflicts %q", m.Conflicts)
	}
	if f.output(f.dir, "rev-parse", "HEAD") != f.head || f.stages() == "" {
		t.Error("HEAD moved or no stages")
	}
	files := read(t, f.dir)
	if files["added"] != "new\n" || files["placed/below"] != "new\n" || files["gone"] != "" || files["ign"] != "local\n" {
		t.Errorf("files %q", files)
	}
	f.open(true)
	// Nothing else writes, and no program of the operator starts.
	if _, err := BeginPublication(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel, f.handle); !errors.Is(err, ErrPending) {
		t.Error("publication:", err)
	}
	p, err := BeginRefresh(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel, f.handle)
	f.do(err)
	if err := p.Merge(t.Context(), f.git, m); !errors.Is(err, ErrPending) {
		t.Error("another merge:", err)
	}
	p.Close()
	if _, _, err := Occupy(f.state, f.setup.WorkspaceDir, f.setup.Principal, f.handle); !errors.Is(err, ErrHeldMerge) {
		t.Error("occupy:", err)
	}
	// A gc in the workspace does not remove what an abort needs.
	f.plain(f.dir, "gc", "--quiet", "--prune=now")
	// A repeat changes nothing, also after the client has edited.
	f.put(f.dir, layout{"text": "resolved\n"})
	f.plain(f.dir, "add", "--all") // No stage is left.
	now := f.all()
	f.do(f.resume())
	if f.all() != now {
		t.Error("a repeat changed the files")
	}
	f.do(f.abort())
	f.aborted(before)
}

// Abort gives up every edit in the files of the merge.
func TestAbortEdits(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	before := f.all()
	f.held()
	for _, name := range []string{"text", "binary", "clean", "added"} {
		f.put(f.dir, layout{name: "mine\n"})
	}
	for _, name := range []string{"theyRemove", "both", "placed/below", "weRemove"} {
		f.put(f.dir, layout{name: ""})
	}
	f.plain(f.dir, "add", "--", "text", "binary")
	f.plain(f.dir, "rm", "--quiet", "--cached", "--", "typed")
	f.do(f.abort())
	f.aborted(before)
}

// A file outside the merge stays, and abort refuses until it is as before.
func TestAbortOutside(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(*mergeFixture)
		file   string
	}{
		"untracked": {func(f *mergeFixture) { f.put(f.dir, layout{"mine": "x\n"}) }, "mine"},
		"edit":      {func(f *mergeFixture) { f.put(f.dir, layout{".gitignore": "ign\nx\n"}) }, ".gitignore"},
		"removed":   {func(f *mergeFixture) { f.put(f.dir, layout{".gitignore": ""}) }, ".gitignore"},
		"staged": {func(f *mergeFixture) {
			f.put(f.dir, layout{".gitignore": "ign\nx\n"})
			f.plain(f.dir, "add", ".gitignore")
			f.put(f.dir, layout{".gitignore": "ign\n"})
		}, ".gitignore"},
		"repository": {func(f *mergeFixture) { f.plain(f.dir, "init", "--quiet", "mine") }, "mine/"},
		"added to the index": {func(f *mergeFixture) {
			f.put(f.dir, layout{"mine": "x\n"})
			f.plain(f.dir, "add", "mine")
		}, "mine"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := heldMerge(t)
			f.held()
			test.change(f)
			before := f.all()
			err := f.abort()
			var outside OutsideError
			if !errors.As(err, &outside) || !slices.Equal([]string(outside), []string{test.file}) || f.all() != before {
				t.Errorf("abort: %v", err)
			}
			f.open(true)
		})
	}
}

// Abort restores a file that the target removes, also where a local file that
// Git ignores is now. It overwrites no such file.
func TestAbortInTheWay(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*mergeFixture){
		"ignored file": func(f *mergeFixture) { f.put(f.dir, layout{"ign": "mine\n"}) },
		"below a directory": func(f *mergeFixture) {
			f.put(f.dir, layout{"placed/ign": "mine\n"})
		},
		"link": func(f *mergeFixture) {
			f.do(os.Remove(filepath.Join(f.dir, "ign")))
			f.do(os.Symlink("text", filepath.Join(f.dir, "ign")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			theirs := layout{}
			for name, content := range holdTheirs {
				theirs[name] = content
			}
			theirs["ign"] = ""
			base := layout{}
			for name, content := range holdBase {
				base[name] = content
			}
			base["ign"] = "tracked\n" // Tracked, though .gitignore names it.
			f := newMerge(t, base, holdOurs, theirs)
			f.held()
			f.plain(f.dir, "add", "--all") // A refusal does not bring back the stages.
			f.put(f.dir, layout{"ign": "x\n"})
			f.do(os.Remove(filepath.Join(f.dir, "ign")))
			if name != "below a directory" {
				f.put(f.dir, layout{"ign": "x\n"})
			}
			change(f)
			before := f.all()
			err := f.abort()
			var blocked *InTheWayError
			if !errors.As(err, &blocked) || f.all() != before {
				t.Errorf("abort: %v", err)
			}
			f.open(true)
		})
	}
}

// The hold overwrites no local file.
func TestHoldInTheWay(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	f.put(f.dir, layout{"added": "mine\n"})
	before := f.all()
	_, err := f.hold(t.Context())
	var blocked *InTheWayError
	if !errors.As(err, &blocked) || f.all() != before || f.ref() != "" {
		t.Errorf("hold: %v", err)
	}
	f.open(false)
}

// After a kill behind each step of the hold, a repeat finishes it, and an abort
// brings back what was there.
func TestHoldKilled(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"recorded", "applied", "staged"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			f := heldMerge(t)
			before := f.all()
			f.killedCtx(step, func(ctx context.Context) { _, err := f.hold(ctx); f.do(err) })
			f.open(true)
			f.do(f.resume())
			if rec := f.record(f.handle); !rec.Merge.Held || f.stages() == "" || f.output(f.dir, "rev-parse", "HEAD") != f.head {
				t.Errorf("%+v", rec.Merge)
			}
			f.do(f.abort())
			f.aborted(before)

			g := heldMerge(t)
			before = g.all()
			g.killedCtx(step, func(ctx context.Context) { _, err := g.hold(ctx); g.do(err) })
			g.do(g.abort())
			g.aborted(before)
		})
	}
}

// An edit after a hold that wrote no file yet cannot be told from a part of it.
func TestHoldKilledThenEdited(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	f.killedCtx("recorded", func(ctx context.Context) { _, err := f.hold(ctx); f.do(err) })
	f.put(f.dir, layout{"text": "mine\n"})
	before := f.all()
	if err := f.resume(); !errors.Is(err, ErrMergeUnresolved) || f.all() != before {
		t.Error("resume:", err)
	}
	if err := f.abort(); !errors.Is(err, ErrMergeUnresolved) || f.all() != before {
		t.Error("abort:", err)
	}
}

func TestAbortKilled(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"abort-staged", "restored"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			f := heldMerge(t)
			before := f.all()
			f.held()
			f.put(f.dir, layout{"text": "mine\n"})
			f.plain(f.dir, "add", "text")
			f.killedCtx(step, func(ctx context.Context) { f.do(f.abortCtx(ctx)) })
			f.open(true)
			p := f.begin()
			if _, _, err := p.Held(t.Context(), f.git); !errors.Is(err, ErrInterrupted) {
				t.Error("held:", err)
			}
			p.Close()
			if step == "abort-staged" {
				// A repeat that writes nothing keeps the mark of the stopped one.
				if err := f.lockedAbort(); !errors.Is(err, gitcmd.ErrIndexLocked) || !f.record(f.handle).Merge.Aborting {
					t.Error("locked:", err)
				}
			}
			// An edit that is newer than the restore stays.
			if step == "restored" {
				old := read(t, f.dir)["text"]
				for _, name := range []string{"text", "added"} {
					f.put(f.dir, layout{name: "new work\n"})
					var edited EditedError
					if err := f.abort(); !errors.As(err, &edited) || string(edited) != name || read(t, f.dir)[name] != "new work\n" {
						t.Error("edited:", name, err)
					}
					f.put(f.dir, layout{name: map[string]string{"text": old}[name]})
				}
			}
			f.do(f.abort())
			f.aborted(before)
		})
	}
}

// Work that is staged after a stopped abort can be newer than the restore, so a
// repeat keeps it.
func TestAbortKilledThenStaged(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"abort-staged", "restored"} {
		// With "text" alone, the other conflicts keep their stages.
		for _, add := range []string{"--all", "text"} {
			t.Run(step+" "+add, func(t *testing.T) {
				t.Parallel()
				f := heldMerge(t)
				before := f.all()
				f.held()
				f.killedCtx(step, func(ctx context.Context) { f.do(f.abortCtx(ctx)) })
				kept := func(work string) {
					t.Helper()
					index := f.output(f.dir, "ls-files", "--stage")
					var edited EditedError
					if err := f.abort(); !errors.As(err, &edited) || string(edited) != "text" {
						t.Error("edited:", err)
					}
					if read(t, f.dir)["text"] != work || f.output(f.dir, "ls-files", "--stage") != index {
						t.Error("the new work is gone")
					}
				}
				f.put(f.dir, layout{"text": "new work\n"})
				f.plain(f.dir, "add", add)
				kept("new work\n")
				// Also after the file has left the index again.
				f.plain(f.dir, "reset", "--quiet", "HEAD", "--", "text")
				kept("new work\n")
				f.plain(f.dir, "restore", "--source=HEAD", "--staged", "--worktree", "text")
				f.do(f.abort())
				f.aborted(before)
			})
		}
	}
}

// Where the hold was never confirmed, a repeat still finishes an abort that has
// written only a part of the files.
func TestAbortKilledInPart(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	before := f.all()
	f.killedCtx("applied", func(ctx context.Context) { _, err := f.hold(ctx); f.do(err) })
	f.killedCtx("abort-staged", func(ctx context.Context) { f.do(f.abortCtx(ctx)) })
	f.put(f.dir, layout{"text": "a part\n"})
	f.do(f.abort())
	f.aborted(before)
}

// Held names the files of the merge that nobody has changed.
func TestHeldSame(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	f.held()
	f.put(f.dir, layout{"added": "mine\n", "clean": "", "both": ""})
	p := f.begin()
	defer p.Close()
	paths, same, err := p.Held(t.Context(), f.git)
	f.do(err)
	changed := slices.DeleteFunc(slices.Clone(paths), func(name string) bool { return slices.Contains(same, name) })
	if !slices.Equal(changed, []string{"added", "both", "clean"}) {
		t.Errorf("changed %q of %q", changed, paths)
	}
}

// A commit by hand during a held merge is refused as any other
// commit that pr-guard did not make.
func TestHeldOtherCommit(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	before := f.all()
	f.held()
	f.plain(f.dir, "add", "--all")
	f.plain(f.dir, "commit", "--quiet", "-m", "mine")
	for name, err := range map[string]error{"resume": f.resume(), "abort": f.abort()} {
		if !errors.Is(err, ErrOtherHead) {
			t.Error(name, err)
		}
	}
	f.open(true)
	f.plain(f.dir, "reset", "--quiet", "--soft", f.head)
	f.do(f.abort())
	f.aborted(before)
}

func TestAbortIndexLocked(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	f.held()
	before := f.all()
	f.put(f.output(f.dir, "rev-parse", "--absolute-git-dir"), layout{"index.lock": "x"})
	if err := f.abort(); !errors.Is(err, gitcmd.ErrIndexLocked) || f.all() != before {
		t.Error(err)
	}
	f.open(true)
	// Also a lock that appears while the abort writes leaves no mark: no file has
	// changed.
	f.do(os.Remove(filepath.Join(f.output(f.dir, "rev-parse", "--absolute-git-dir"), "index.lock")))
	if err := f.lockedAbort(); !errors.Is(err, gitcmd.ErrIndexLocked) || f.record(f.handle).Merge.Aborting {
		t.Error("locked later:", err)
	}
}

// A stopped Git can leave the lock after it wrote a part of the files. Then the
// mark stays, so that they cannot pass for a resolution.
func TestAbortStoppedGit(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	f.held()
	lock := filepath.Join(f.output(f.dir, "rev-parse", "--absolute-git-dir"), "index.lock")
	f.shim("read-tree", "printf 'part\\n' >'"+filepath.Join(f.dir, "text")+"'; : >'"+lock+"'; kill -9 $$")
	if err := f.abort(); err == nil || errors.Is(err, gitcmd.ErrIndexLocked) {
		t.Error("abort:", err)
	}
	if !f.record(f.handle).Merge.Aborting {
		t.Error("no mark")
	}
}

// lockedAbort aborts while another program takes the index lock, after the
// abort has written the stages.
func (f *mergeFixture) lockedAbort() error {
	f.t.Helper()
	dir := f.output(f.dir, "rev-parse", "--absolute-git-dir")
	reached := false
	ctx := withHooks(f.t.Context(), hooks{mergeStep: func(now string) {
		if now == "abort-staged" {
			reached = true
			f.put(dir, layout{"index.lock": "x"})
		}
	}})
	err := f.abortCtx(ctx)
	if !reached {
		f.t.Fatal("the abort did not reach its write")
	}
	f.do(os.Remove(filepath.Join(dir, "index.lock")))
	return err
}

func TestHeldDamagedRecord(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	f.held()
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	rec := f.record(f.handle)
	for name, change := range map[string]func(*Merging){
		"no tree":      func(m *Merging) { m.Tree = "" },
		"no conflicts": func(m *Merging) { m.Conflicts = nil },
		"next head": func(m *Merging) {
			m.Next = &Merging{Head: m.Base, Base: m.Base, Tree: m.Tree, Conflicts: m.Conflicts, Held: true}
		},
	} {
		m := *rec.Merge
		change(&m)
		damaged := rec
		damaged.Merge = &m
		lock := mustLock(t, records, f.handle)
		f.do(lock.Write(recordVersion, damaged))
		lock.Close()
		if _, err := load(records, f.handle); !errors.Is(err, errDamaged) {
			t.Error(name, err)
		}
	}
}

// conclude holds the merge and makes a merge commit of the held tree, as a
// completion does of the files.
func (f *mergeFixture) conclude() Merging {
	f.t.Helper()
	m := f.held()
	m.Held = true
	m.Commit = f.output(f.dir, "commit-tree", m.Tree, "-p", f.head, "-p", f.target, "-m", "merge")
	return m
}

func (f *mergeFixture) end(m Merging) error {
	f.t.Helper()
	return f.endCtx(f.t.Context(), m)
}

func (f *mergeFixture) endCtx(ctx context.Context, m Merging) error {
	f.t.Helper()
	p := f.begin()
	defer p.Close()
	return p.Merge(ctx, f.git, m)
}

// completed checks that the merge has ended with the commit.
func (f *mergeFixture) completed(commit string) {
	f.t.Helper()
	status := f.output(f.dir, "status", "--porcelain")
	if rec := f.record(f.handle); f.output(f.dir, "rev-parse", "HEAD") != commit || status != "" ||
		rec.Merge != nil || rec.Base != f.target || rec.Refreshed != commit || f.ref() != "" {
		f.t.Errorf("after complete: %q %+v %q", status, rec.Merge, f.ref())
	}
	f.open(false)
}

// After a kill behind each step of a completion, a repeat finishes it.
func TestCompleteKilled(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"recorded", "indexed", "moved"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			f := heldMerge(t)
			move := f.conclude()
			f.killedCtx(step, func(ctx context.Context) { f.do(f.endCtx(ctx, move)) })
			f.open(true)
			if err := f.abort(); !errors.Is(err, ErrInterrupted) {
				t.Error("abort:", err)
			}
			p := f.begin()
			if _, _, err := p.Held(t.Context(), f.git); !errors.Is(err, ErrInterrupted) {
				t.Error("held:", err)
			}
			p.Close()
			f.do(f.resume())
			f.completed(move.Commit)
		})
	}
}

// A completion that cannot write the index leaves the merge held.
func TestCompleteIndexLocked(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	before := f.all()
	move := f.conclude()
	ref := f.ref()
	dir := f.output(f.dir, "rev-parse", "--absolute-git-dir")
	f.put(dir, layout{"index.lock": "x"})
	if err := f.end(move); !errors.Is(err, gitcmd.ErrIndexLocked) {
		t.Fatal(err)
	}
	f.do(os.Remove(filepath.Join(dir, "index.lock")))
	if rec := f.record(f.handle); !rec.Merge.Held || rec.Merge.Commit != "" || f.ref() != ref {
		t.Errorf("%+v", rec.Merge)
	}
	f.do(f.abort())
	f.aborted(before)
}

// Abort succeeds after the user moves a "path~commit" conflict to its plain
// path and stages it (resolving a file/directory conflict) and restores HEAD
// cleanly. Without staging, protect refuses the untracked plain file as
// InTheWayError rather than OutsideError.
func TestAbortAfterMovingMadeName(t *testing.T) {
	t.Parallel()
	t.Run("our file moved over their dir", func(t *testing.T) {
		t.Parallel()
		f := newMerge(t, layout{"entry": "base\n", "other": "o\n"}, layout{"entry": "ours\n"}, layout{"entry": "", "entry/below": "theirs\n"})
		before := f.all()
		f.held()
		made := "entry~" + f.head
		f.do(os.RemoveAll(filepath.Join(f.dir, "entry")))
		f.do(os.Rename(filepath.Join(f.dir, made), filepath.Join(f.dir, "entry")))
		var blocked *InTheWayError
		if err := f.abort(); !errors.As(err, &blocked) || len(blocked.Files) != 1 || blocked.Files[0] != (Obstacle{"entry", false}) {
			t.Fatalf("unstaged abort: %v, want InTheWayError for untracked entry", err)
		}
		f.plain(f.dir, "add", "entry")
		f.do(f.abort())
		if now := f.all(); now != before {
			t.Fatalf("after abort:\n%s\nwant:\n%s", now, before)
		}
		if f.ref() != "" {
			t.Fatalf("merge ref left: %q", f.ref())
		}
		f.open(false)
	})

	t.Run("their file moved over our dir", func(t *testing.T) {
		t.Parallel()
		f := newMerge(t, layout{"other": "o\n"}, layout{"entry/below": "ours\n"}, layout{"entry": "theirs\n"})
		before := f.all()
		f.held()
		made := "entry~" + f.target
		f.do(os.RemoveAll(filepath.Join(f.dir, "entry")))
		f.do(os.Rename(filepath.Join(f.dir, made), filepath.Join(f.dir, "entry")))
		var blocked *InTheWayError
		if err := f.abort(); !errors.As(err, &blocked) || len(blocked.Files) != 1 || blocked.Files[0] != (Obstacle{"entry", false}) {
			t.Fatalf("unstaged abort: %v, want InTheWayError for untracked entry", err)
		}
		f.plain(f.dir, "add", "entry")
		f.do(f.abort())
		if now := f.all(); now != before {
			t.Fatalf("after abort:\n%s\nwant:\n%s", now, before)
		}
		if f.ref() != "" {
			t.Fatalf("merge ref left: %q", f.ref())
		}
		f.open(false)
	})

	t.Run("their file moved over our dir untracked descendant", func(t *testing.T) {
		t.Parallel()
		f := newMerge(t, layout{"other": "o\n"}, layout{"entry/below": "ours\n"}, layout{"entry": "theirs\n"})
		f.held()
		f.plain(f.dir, "rm", "--cached", "entry/below")
		f.put(f.dir, layout{"entry/below": "new untracked\n"})
		wantStages := f.output(f.dir, "ls-files", "--stage")
		var blocked *InTheWayError
		if err := f.abort(); !errors.As(err, &blocked) || !slices.Equal(blocked.Files, []Obstacle{{"entry/below", false}}) {
			t.Fatalf("abort: %v, want InTheWayError for untracked entry/below", err)
		}
		if got := read(t, f.dir)["entry/below"]; got != "new untracked\n" {
			t.Fatalf("entry/below = %q, want untracked content preserved", got)
		}
		if got := f.output(f.dir, "ls-files", "--stage"); got != wantStages {
			t.Fatalf("index changed:\n%s\nwant:\n%s", got, wantStages)
		}
		if rec := f.record(f.handle); !rec.Merge.Held || rec.Merge.Aborting {
			t.Fatalf("merge record = %+v, want held and not aborting", rec.Merge)
		}
	})
}

// Abort succeeds after editing a stage-less conflict where HEAD and Tree agree,
// both when the path is absent in both trees and when it is present in both.
func TestAbortStagelessConflict(t *testing.T) {
	t.Parallel()
	t.Run("absent in both trees", func(t *testing.T) {
		t.Parallel()
		f := newMerge(t,
			layout{"old": "some content\nof a file\n", "other": "o\n"},
			layout{"old": "", "new1": "some content\nof a file\n"},
			layout{"old": "", "new2": "some content\nof a file\n"},
		)
		before := f.all()
		m := f.held()
		if !slices.Contains(m.Conflicts, "old") {
			t.Fatalf("conflicts %q missing old", m.Conflicts)
		}
		f.put(f.dir, layout{"old": "edited\n"})
		f.do(f.abort())
		if now := f.all(); now != before {
			t.Fatalf("after abort:\n%s\nwant:\n%s", now, before)
		}
		f.open(false)
	})

	t.Run("present in both trees", func(t *testing.T) {
		t.Parallel()
		f := heldMerge(t)
		f.put(f.dir, layout{"ign": "local\n"})
		before := f.all()
		f.held()
		// Add a conflict entry that has no stage in m.Stages and is not in Returned,
		// with identical HEAD and Tree entries ("note").
		records, err := store.Open(f.state, recordKind)
		f.do(err)
		rec := f.record(f.handle)
		rec.Merge.Conflicts = append(rec.Merge.Conflicts, "note")
		slices.Sort(rec.Merge.Conflicts)
		rec.Merge.Returned = nil
		lock := mustLock(t, records, f.handle)
		f.do(lock.Write(recordVersion, rec))
		f.do(lock.Close())
		records.Close()
		f.put(f.dir, layout{"note": "edited\n"})
		f.do(f.abort())
		f.aborted(before)
	})

	t.Run("truly stageless absent in both trees", func(t *testing.T) {
		t.Parallel()
		f := heldMerge(t)
		before := f.all()
		f.held()
		records, err := store.Open(f.state, recordKind)
		f.do(err)
		rec := f.record(f.handle)
		rec.Merge.Conflicts = append(rec.Merge.Conflicts, "ghost")
		slices.Sort(rec.Merge.Conflicts)
		rec.Merge.Returned = nil
		lock := mustLock(t, records, f.handle)
		f.do(lock.Write(recordVersion, rec))
		f.do(lock.Close())
		records.Close()
		f.put(f.dir, layout{"ghost": "untracked\n"})
		wantStages := f.output(f.dir, "ls-files", "--stage")
		var blocked *InTheWayError
		if err := f.abort(); !errors.As(err, &blocked) || !slices.Equal(blocked.Files, []Obstacle{{"ghost", false}}) {
			t.Fatalf("abort: %v, want InTheWayError for untracked ghost", err)
		}
		if got := read(t, f.dir)["ghost"]; got != "untracked\n" {
			t.Fatalf("ghost = %q, want untracked content preserved", got)
		}
		if got := f.output(f.dir, "ls-files", "--stage"); got != wantStages {
			t.Fatalf("index changed:\n%s\nwant:\n%s", got, wantStages)
		}
		f.plain(f.dir, "add", "ghost")
		f.do(f.abort())
		f.aborted(before)
	})
}

func TestCompleteDistinctTreeSurvivesGC(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*mergeFixture, string, Merging, Merging) {
		t.Helper()
		f := newMerge(t, layout{"text": "1\n"}, layout{"text": "ours\n"}, layout{"text": "theirs\n"})
		before := f.all()
		m := f.held()
		f.put(f.dir, layout{"text": "resolved\n"})
		f.plain(f.dir, "add", "text")
		resolvedTree := f.output(f.dir, "write-tree")
		if resolvedTree == m.Tree {
			t.Fatalf("expected resolved tree distinct from held tree %s", m.Tree)
		}
		commit := f.output(f.dir, "commit-tree", resolvedTree, "-p", f.head, "-p", f.target, "-m", "resolved")
		move := m
		move.Held = true
		move.Commit = commit
		return f, before, m, move
	}

	t.Run("killed before record write", func(t *testing.T) {
		t.Parallel()
		f, before, m, move := setup(t)
		f.killedCtx("pinned", func(ctx context.Context) { f.do(f.endCtx(ctx, move)) })
		rec := f.record(f.handle)
		if !rec.Merge.Waiting() || !rec.Merge.Held || rec.Merge.Tree != m.Tree {
			t.Fatalf("record = %+v, want waiting held merge %s", rec.Merge, m.Tree)
		}
		f.plain(f.dir, "gc", "--quiet", "--prune=now")
		f.plain(f.dir, "cat-file", "-e", m.Tree)
		f.do(f.abort())
		if now := f.all(); now != before || f.ref() != "" {
			t.Fatalf("after abort: ref=%q\n%s\nwant:\n%s", f.ref(), now, before)
		}
		f.open(false)
	})

	t.Run("refused with index lock", func(t *testing.T) {
		t.Parallel()
		f, before, m, move := setup(t)
		dir := f.output(f.dir, "rev-parse", "--absolute-git-dir")
		f.put(dir, layout{"index.lock": "x"})
		if err := f.end(move); !errors.Is(err, gitcmd.ErrIndexLocked) {
			t.Fatalf("end: %v, want ErrIndexLocked", err)
		}
		f.do(os.Remove(filepath.Join(dir, "index.lock")))
		if commitRef := f.output(f.dir, "for-each-ref", "refs/pr-guard/commit"); commitRef != "" {
			t.Fatalf("commit ref left: %q", commitRef)
		}
		if mergeRef := f.output(f.dir, "for-each-ref", "--format=%(objectname)", "refs/pr-guard/merge/"+f.handle); mergeRef != m.Tree {
			t.Fatalf("merge ref = %q, want %q", mergeRef, m.Tree)
		}
		f.plain(f.dir, "gc", "--quiet", "--prune=now")
		f.do(f.abort())
		if now := f.all(); now != before || f.ref() != "" {
			t.Fatalf("after abort: ref=%q\n%s\nwant:\n%s", f.ref(), now, before)
		}
		f.open(false)
	})

	t.Run("killed after record write", func(t *testing.T) {
		t.Parallel()
		f, _, _, move := setup(t)
		f.killedCtx("recorded", func(ctx context.Context) { f.do(f.endCtx(ctx, move)) })
		f.plain(f.dir, "gc", "--quiet", "--prune=now")
		f.do(f.resume())
		f.completed(move.Commit)
	})
}

// A non-ErrIndexLocked failure in stage() must not persist Aborting=true, so a
// later retry succeeds without a false EditedError.
func TestAbortStageFailureLeavesAbortingFalse(t *testing.T) {
	t.Parallel()
	f := heldMerge(t)
	before := f.all()
	f.held()
	gitDir := f.output(f.dir, "rev-parse", "--absolute-git-dir")
	f.shim("update-index", "if [ \"$GIT_INDEX_FILE\" = '"+filepath.Join(gitDir, "index")+"' ]; then exit 1; fi")
	wantLease := f.setLease(time.Now().Add(time.Minute))
	if err := f.abort(); err == nil {
		t.Fatal("expected abort failure from stage()")
	}
	rec := f.record(f.handle)
	if rec.Merge.Aborting {
		t.Fatal("Aborting was persisted as true after stage() failure")
	}
	if !rec.LeaseEnd.Equal(wantLease) {
		t.Fatalf("LeaseEnd = %v, want %v", rec.LeaseEnd, wantLease)
	}
	// Edit a conflicted file and retry with real git: must not hit EditedError.
	bin, err := exec.LookPath("git")
	f.do(err)
	f.git, err = gitcmd.New(bin)
	f.do(err)
	f.put(f.dir, layout{"text": "retry edit\n"})
	f.do(f.abort())
	f.aborted(before)
}

func TestResolveInProgressRefused(t *testing.T) {
	t.Parallel()
	f, _ := toMove(t)
	gitDir := f.output(f.dir, "rev-parse", "--absolute-git-dir")
	f.do(os.Mkdir(filepath.Join(gitDir, "rebase-merge"), 0o700))

	p := f.begin()
	if _, _, err := p.Held(t.Context(), f.git); !errors.Is(err, errInProgress) {
		t.Errorf("Held: %v, want %v", err, errInProgress)
	}
	if err := p.MoveHeld(t.Context(), f.git, f.target); !errors.Is(err, errInProgress) {
		t.Errorf("MoveHeld: %v, want %v", err, errInProgress)
	}
	if err := p.Abort(t.Context(), f.git); !errors.Is(err, errInProgress) {
		t.Errorf("Abort: %v, want %v", err, errInProgress)
	}
	p.Close()
	f.open(true)
}

func TestAbortRefusedPreservesLease(t *testing.T) {
	t.Parallel()
	t.Run("index locked", func(t *testing.T) {
		t.Parallel()
		f := heldMerge(t)
		f.held()
		wantLease := f.setLease(time.Now().Add(time.Minute))
		f.put(f.output(f.dir, "rev-parse", "--absolute-git-dir"), layout{"index.lock": "x"})
		if err := f.abort(); !errors.Is(err, gitcmd.ErrIndexLocked) {
			t.Fatalf("abort: %v, want ErrIndexLocked", err)
		}
		if got := f.record(f.handle).LeaseEnd; !got.Equal(wantLease) {
			t.Fatalf("LeaseEnd = %v, want %v", got, wantLease)
		}
	})

	t.Run("in the way", func(t *testing.T) {
		t.Parallel()
		theirs := layout{}
		for name, content := range holdTheirs {
			theirs[name] = content
		}
		theirs["ign"] = ""
		base := layout{}
		for name, content := range holdBase {
			base[name] = content
		}
		base["ign"] = "tracked\n"
		f := newMerge(t, base, holdOurs, theirs)
		f.held()
		f.plain(f.dir, "add", "--all")
		f.put(f.dir, layout{"ign": "x\n"})
		f.do(os.Remove(filepath.Join(f.dir, "ign")))
		f.put(f.dir, layout{"ign": "mine\n"})
		wantLease := f.setLease(time.Now().Add(time.Minute))
		err := f.abort()
		var blocked *InTheWayError
		if !errors.As(err, &blocked) {
			t.Fatalf("abort: %v, want InTheWayError", err)
		}
		if got := f.record(f.handle).LeaseEnd; !got.Equal(wantLease) {
			t.Fatalf("LeaseEnd = %v, want %v", got, wantLease)
		}
	})

	t.Run("in the way after staging", func(t *testing.T) {
		t.Parallel()
		theirs := layout{}
		for name, content := range holdTheirs {
			theirs[name] = content
		}
		theirs["ign"] = ""
		base := layout{}
		for name, content := range holdBase {
			base[name] = content
		}
		base["ign"] = "tracked\n"
		f := newMerge(t, base, holdOurs, theirs)
		f.held()
		f.plain(f.dir, "add", "--all")
		wantLease := f.setLease(time.Now().Add(time.Minute))
		ctx := withHooks(t.Context(), hooks{mergeStep: func(now string) {
			if now == "abort-staged" {
				f.put(f.dir, layout{"ign": "mine\n"})
			}
		}})
		err := f.abortCtx(ctx)
		var blocked *InTheWayError
		if !errors.As(err, &blocked) {
			t.Fatalf("abort: %v, want InTheWayError", err)
		}
		rec := f.record(f.handle)
		if rec.Merge.Aborting {
			t.Fatal("Aborting remained true after untouched InTheWayError")
		}
		if !rec.LeaseEnd.Equal(wantLease) {
			t.Fatalf("LeaseEnd = %v, want %v", rec.LeaseEnd, wantLease)
		}
	})
}
