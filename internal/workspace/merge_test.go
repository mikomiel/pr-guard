//go:build linux || darwin

package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

var mergeEnv = []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
	"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"}

type mergeFixture struct {
	*createFixture
	handle, dir, head, target string
}

// newMerge makes a workspace with the files of base, a commit of its own with
// ours, and a target branch with theirs. An empty content removes a file.
func newMerge(t *testing.T, base, ours, theirs layout) *mergeFixture {
	t.Helper()
	f := &mergeFixture{createFixture: newCreate(t)}
	f.commitIn(f.seed, base)
	f.push()
	handle, err := f.create(t.Context(), "")
	f.do(err)
	f.handle, f.dir = handle, filepath.Join(f.setup.WorkspaceDir, handle)
	if ours != nil {
		f.commitIn(f.dir, ours)
	}
	f.head = f.output(f.dir, "rev-parse", "HEAD")
	f.commitIn(f.seed, theirs)
	f.push()
	_, f.target, err = FetchTarget(t.Context(), f.git, f.state, f.remote)
	f.do(err)
	return f
}

func (f *mergeFixture) commitIn(dir string, files layout) {
	f.t.Helper()
	f.put(dir, files)
	f.plain(dir, "add", "--all", "--force")
	f.plain(dir, "commit", "--quiet", "--allow-empty", "-m", "change")
}

func (f *mergeFixture) put(dir string, files layout) {
	f.t.Helper()
	// Removals first: a directory can take the place of a file.
	for name, content := range files {
		if content == "" {
			f.do(os.Remove(filepath.Join(dir, name)))
		}
	}
	for name, content := range files {
		full := filepath.Join(dir, name)
		if content == "" {
			continue
		}
		f.do(os.MkdirAll(filepath.Dir(full), 0o700))
		f.do(os.WriteFile(full, []byte(content), 0o600))
	}
}

// all is HEAD, the index and the files of the workspace.
func (f *mergeFixture) all() string {
	f.t.Helper()
	files := read(f.t, f.dir)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	var b strings.Builder
	b.WriteString(f.output(f.dir, "rev-parse", "HEAD") + "\n" + f.output(f.dir, "ls-files", "--stage") + "\n")
	for _, name := range names {
		b.WriteString(name + "=" + files[name] + "\n")
	}
	return b.String()
}

func (f *mergeFixture) begin() *Publication {
	f.t.Helper()
	p, err := BeginRefresh(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel, f.handle)
	f.do(err)
	return p
}

// merge plans the merge of the target into HEAD and makes it.
func (f *mergeFixture) merge(ctx context.Context) (Merging, []string, error) {
	f.t.Helper()
	p := f.begin()
	defer p.Close()
	m, err := p.PlanMerge(ctx, f.git, f.head, f.head, f.target, mergeEnv)
	if err == nil && m.Conflicts == nil {
		err = p.Merge(ctx, f.git, m)
	}
	return m, m.Conflicts, err
}

// open checks whether a move is left in the record.
func (f *mergeFixture) open(want bool) {
	f.t.Helper()
	lanes, err := Lanes(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel)
	f.do(err)
	if rec := f.record(f.handle); (rec.Merge != nil) != want || lanes[0].Unresolved != want {
		f.t.Errorf("record: merge %+v, unresolved %v, want %v", rec.Merge, lanes[0].Unresolved, want)
	}
}

// based checks that the base is the target and that a preview accepts the
// commit of the workspace.
func (f *mergeFixture) based() {
	f.t.Helper()
	view, err := Look(f.state, f.setup.WorkspaceDir, f.setup.Principal, f.handle)
	f.do(err)
	report, err := view.Report(f.t.Context(), f.git, "absent", nil)
	if err != nil || report.Base != f.target {
		f.t.Errorf("preview: base %s, %v, want %s", report.Base, err, f.target)
	}
}

var (
	mergeBase = layout{"a": "one\n", "b": "two\n", "keep": "k\n", ".gitignore": "ign*\n"}
	ourSide   = layout{"keep": "mine\n"}
	theirSide = layout{"a": "theirs\n", "b": "new\n", "c": "added\n"}
)

func TestMergeClean(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	f.put(f.dir, layout{"other": "untracked", "keep": "edited\n"})
	m, conflicts, err := f.merge(t.Context())
	if err != nil || conflicts != nil {
		t.Fatal(conflicts, err)
	}
	f.open(false)
	if got := f.output(f.dir, "log", "-1", "--format=%H %P"); got != m.Commit+" "+f.head+" "+f.target {
		t.Errorf("commit and parents %q", got)
	}
	if status := f.output(f.dir, "status", "--porcelain"); status != "M keep\n?? other" {
		t.Errorf("status %q", status)
	}
	f.based()

	// The result has the target, so a repeat moves nothing.
	f.head = m.Commit
	if m, _, err = f.merge(t.Context()); err != nil || m.Commit != f.head {
		t.Errorf("repeat: %+v, %v", m, err)
	}
	f.based()
}

func TestMergeFastForward(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, nil, theirSide)
	m, _, err := f.merge(t.Context())
	if rec := f.record(f.handle); err != nil || m.Commit != f.target || rec.Base != f.target || rec.Refreshed != "" {
		t.Errorf("%+v, base %s, refreshed %q, %v", m, rec.Base, rec.Refreshed, err)
	}
	f.based()
}

func TestMergeConflict(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, layout{"a": "ours\n", "b": ""}, theirSide)
	before := f.all()
	_, conflicts, err := f.merge(t.Context())
	if err != nil || !slices.Equal(conflicts, []string{"a", "b"}) || f.all() != before {
		t.Errorf("conflicts %q, %v", conflicts, err)
	}
	f.open(false)
}

// A file with a directory in its place has the name that Git gives it.
func TestMergeConflictPaths(t *testing.T) {
	t.Parallel()
	file, dir := layout{"a.txt": "file\n"}, layout{"a.txt/y": "below\n"}
	split := layout{"d/b": "", "d/1": "", "d/2": "", "d/3": "", "d/4": "",
		"e/1": "content of 1\n", "e/2": "content of 2\n", "g/3": "content of 3\n", "g/4": "content of 4\n"}
	for name, test := range map[string]struct {
		base, ours, theirs layout
		want               string
	}{
		"our file":   {mergeBase, file, dir, "a.txt~OURS"},
		"their file": {mergeBase, dir, file, "a.txt~THEIRS"},
		// The split has no stage, and the file has one.
		"split and file": {layout{"c": "base\n", "d/1": "content of 1\n", "d/2": "content of 2\n", "d/3": "content of 3\n", "d/4": "content of 4\n"},
			layout{"c": "ours\n", "d/b": "", "d/1": "", "d/2": "", "d/3": "", "d/4": "",
				"e/1": "content of 1\n", "e/2": "content of 2\n", "g/3": "content of 3\n", "g/4": "content of 4\n"},
			layout{"c": "theirs\n", "d/new": "new\n"}, "c d"},
		// One message names the staged file and both files that could not follow.
		"file in the way": {layout{"d1/x": "content of x\n", "d2/y": "content of y\n"},
			layout{"d1/x": "", "d2/y": "", "e/x": "content of x\n", "e/y": "content of y\n", "e/foo": "ours\n"},
			layout{"d1/foo": "one\n", "d2/foo": "two\n", "e/foo": "theirs\n"}, "e/foo d1/foo d2/foo"},
		"two new names": {layout{"old": "some content\nof a file\n"}, layout{"old": "", "new1": "some content\nof a file\n"},
			layout{"old": "", "new2": "some content\nof a file\n"}, "new1 new2 old"},
		// Git names the old path too, but only the new one needs a person.
		"renamed and removed": {layout{"old": "some content\nof a file\n"}, layout{"old": "", "new": "some content\nof a file\n"},
			layout{"old": ""}, "new"},
		"directory split": {layout{"d/1": "content of 1\n", "d/2": "content of 2\n", "d/3": "content of 3\n", "d/4": "content of 4\n"}, split, layout{"d/new": "new\n"}, "d"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMerge(t, test.base, test.ours, test.theirs)
			before := f.all()
			_, conflicts, err := f.merge(t.Context())
			want := strings.NewReplacer("OURS", f.head, "THEIRS", f.target).Replace(test.want)
			if err != nil || strings.Join(conflicts, " ") != want || f.all() != before {
				t.Errorf("conflicts %q, %v", conflicts, err)
			}
			f.open(false)
		})
	}
}

// shim lets a shell command run before each Git command that has a word.
func (f *mergeFixture) shim(word, script string) {
	f.t.Helper()
	bin, err := exec.LookPath("git")
	f.do(err)
	shim := filepath.Join(filepath.Dir(f.state), "shim")
	f.do(os.WriteFile(shim, []byte("#!/bin/sh\ncase \"$*\" in *' "+word+" '*) "+script+
		";; esac\nexec '"+bin+"' \"$@\"\n"), 0o700))
	f.git, err = gitcmd.New(shim)
	f.do(err)
}

func TestMergeConflictWithoutPath(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	f.shim("merge-tree", "printf '%040d\\0' 1; exit 1")
	if _, _, err := f.merge(t.Context()); !errors.Is(err, errNoPath) {
		t.Errorf("error %v", err)
	}
	f.open(false)
}

// What changes between the plan and the merge leaves no record.
func TestMergeChangedSincePlan(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(*mergeFixture)
		is     func(error) bool
	}{
		"edit": {func(f *mergeFixture) { f.put(f.dir, layout{"c": "mine\n"}) }, func(err error) bool {
			var blocked *InTheWayError
			return errors.As(err, &blocked)
		}},
		// Apply alone would take this move: the target removes the file too.
		"removed file": {func(f *mergeFixture) { f.put(f.dir, layout{"a": ""}) }, func(err error) bool {
			var blocked *InTheWayError
			return errors.As(err, &blocked)
		}},
		"commit": {func(f *mergeFixture) { f.commitIn(f.dir, layout{"mine": "x\n"}) },
			func(err error) bool { return errors.Is(err, errHeadMoved) }},
		"index.lock": {func(f *mergeFixture) {
			f.put(f.output(f.dir, "rev-parse", "--absolute-git-dir"), layout{"index.lock": "x"})
		}, func(err error) bool { return errors.Is(err, gitcmd.ErrIndexLocked) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMerge(t, mergeBase, ourSide, layout{"a": "", "b": "new\n", "c": "added\n"})
			p := f.begin()
			defer p.Close()
			m, err := p.PlanMerge(t.Context(), f.git, f.head, f.head, f.target, mergeEnv)
			f.do(err)
			test.change(f)
			if err := p.Merge(t.Context(), f.git, m); !test.is(err) {
				t.Errorf("error %v", err)
			}
			p.Close()
			f.open(false)
		})
	}
}

// Another Git command can take the index just before pr-guard writes it.
func TestMergeIndexLockedByGit(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	lock := filepath.Join(f.output(f.dir, "rev-parse", "--absolute-git-dir"), "index.lock")
	before := f.all()
	f.shim("update-index", ": >'"+lock+"'")
	if _, _, err := f.merge(t.Context()); !errors.Is(err, gitcmd.ErrIndexLocked) {
		t.Errorf("error %v", err)
	}
	f.do(os.Remove(lock))
	if f.all() != before {
		t.Error("the workspace changed")
	}
	f.open(false)
}

// A stopped Git can leave the lock after it wrote a part of the files.
func TestMergeStoppedGit(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, layout{"b": "new\n", "c": "added\n"})
	lock := filepath.Join(f.output(f.dir, "rev-parse", "--absolute-git-dir"), "index.lock")
	f.shim("read-tree", "printf 'new\\n' >'"+filepath.Join(f.dir, "b")+"'; : >'"+lock+"'; kill -9 $$")
	if _, _, err := f.merge(t.Context()); err == nil || errors.Is(err, gitcmd.ErrIndexLocked) {
		t.Errorf("error %v", err)
	}
	f.open(true)
	f.do(os.Remove(lock))
	if err := f.resume(); !errors.Is(err, ErrMergeUnresolved) {
		t.Errorf("error %v", err)
	}
	f.open(true)
}

// The files have changed when HEAD is still to move, so this is no ErrIndexLocked.
func TestMergeLockBeforeHead(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	lock := filepath.Join(f.output(f.dir, "rev-parse", "--absolute-git-dir"), "index.lock")
	f.shim("update-ref HEAD", ": >'"+lock+"'; exit 1")
	if _, _, err := f.merge(t.Context()); err == nil || errors.Is(err, gitcmd.ErrIndexLocked) {
		t.Errorf("error %v", err)
	}
	f.open(true)
	f.do(os.Remove(lock))
	bin, err := exec.LookPath("git")
	f.do(err)
	f.git, err = gitcmd.New(bin)
	f.do(err)
	f.do(f.resume())
	f.open(false)
	f.based()
}

// Also a plan that changes nothing is refused if HEAD has moved.
func TestMergeNothingHeadMoved(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	m, _, err := f.merge(t.Context())
	f.do(err)
	p := f.begin()
	defer p.Close()
	again, err := p.PlanMerge(t.Context(), f.git, m.Commit, m.Commit, f.target, mergeEnv)
	if err != nil || again.Commit != m.Commit {
		t.Fatalf("plan %+v, %v", again, err)
	}
	f.do(p.Merge(t.Context(), f.git, again))
	f.commitIn(f.dir, layout{"mine": "x\n"})
	if err := p.Merge(t.Context(), f.git, again); !errors.Is(err, errHeadMoved) {
		t.Errorf("error %v", err)
	}
	p.Close()
	f.open(false)
}

// A move that must be pushed leaves the workspace unresolved, also after an
// interrupted move, until the push is confirmed. It does not stop a publication.
func TestMergeUnpushed(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	p := f.begin()
	m, err := p.PlanMerge(t.Context(), f.git, f.head, f.head, f.target, mergeEnv)
	f.do(err)
	m.Send = true
	ctx := withHooks(t.Context(), hooks{mergeStep: func(now string) {
		if now == "recorded" {
			panic("kill")
		}
	}})
	func() {
		defer func() { recover() }()
		f.do(p.Merge(ctx, f.git, m))
	}()
	p.Close()
	f.do(f.resume())

	lanes := func(want bool) {
		t.Helper()
		lanes, err := Lanes(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel)
		if err != nil || lanes[0].Unresolved != want {
			t.Errorf("lanes %+v, %v, want unresolved %v", lanes, err, want)
		}
	}
	lanes(true)
	p, err = BeginPublication(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel, f.handle)
	f.do(err)
	defer p.Close()
	if p.Unpushed() != m.Commit {
		t.Errorf("unpushed %q", p.Unpushed())
	}
	lanes(false) // The write runs.
	f.do(p.ClearUnpushed())
	p.Close()
	lanes(false)
	if rec := f.record(f.handle); rec.Unpushed != "" {
		t.Errorf("unpushed %q", rec.Unpushed)
	}
}

// A local file that the move would change stops it before the first change.
func TestMergeRefused(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change  func(*mergeFixture)
		file    string
		tracked bool
		theirs  layout
	}{
		"edit":    {func(f *mergeFixture) { f.put(f.dir, layout{"b": "mine\n"}) }, "b", true, nil},
		"staged":  {func(f *mergeFixture) { f.put(f.dir, layout{"c": "mine\n"}); f.plain(f.dir, "add", "c") }, "c", true, nil},
		"removed": {func(f *mergeFixture) { f.put(f.dir, layout{"b": ""}) }, "b", true, nil},
		// Apply alone would take this move.
		"removed on both sides": {func(f *mergeFixture) { f.put(f.dir, layout{"b": ""}) }, "b", true, layout{"b": ""}},
		"untracked":             {func(f *mergeFixture) { f.put(f.dir, layout{"c": "mine\n"}) }, "c", false, nil},
		"ignored":               {func(f *mergeFixture) { f.put(f.dir, layout{"ign": "mine\n"}) }, "ign", false, layout{"ign/x": "new\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			theirs := test.theirs
			if theirs == nil {
				theirs = layout{"b": "new\n", "c": "added\n"}
			}
			f := newMerge(t, mergeBase, ourSide, theirs)
			test.change(f)
			before := f.all()
			p := f.begin()
			_, err := p.PlanMerge(t.Context(), f.git, f.head, f.head, f.target, mergeEnv)
			p.Close()
			var blocked *InTheWayError
			if !errors.As(err, &blocked) || len(blocked.Files) != 1 || blocked.Files[0] != (Obstacle{test.file, test.tracked}) {
				t.Errorf("error %v, %+v", err, blocked)
			}
			if f.all() != before {
				t.Error("the workspace changed")
			}
			f.open(false)
		})
	}
}

func TestMergeUnmergedIndex(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	id := f.output(f.dir, "rev-parse", "HEAD:keep")
	cmd := f.command(f.dir, "update-index", "--index-info")
	cmd.Stdin = strings.NewReader("0 " + strings.Repeat("0", 40) + "\tkeep\n100644 " + id + " 2\tkeep\n")
	f.do(cmd.Run())
	if _, _, err := f.merge(t.Context()); !errors.Is(err, errUnmerged) {
		t.Errorf("error %v", err)
	}
	f.open(false)
}

// .gitattributes of either side and of the files on disk do not change the
// merge.
func TestMergeAttributes(t *testing.T) {
	t.Parallel()
	base := layout{"u": "one\n", ".gitattributes": "u merge=union\n"}
	f := newMerge(t, base, layout{"u": "ours\n"}, layout{"u": "theirs\n"})
	if _, conflicts, err := f.merge(t.Context()); err != nil || !slices.Equal(conflicts, []string{"u"}) {
		t.Errorf("conflicts %q, %v", conflicts, err)
	}
}

// interrupted merges and stops at a step, as a kill would.
func (f *mergeFixture) interrupted(step string) Merging {
	f.t.Helper()
	ctx := withHooks(f.t.Context(), hooks{mergeStep: func(now string) {
		if now == step {
			panic(step)
		}
	}})
	var m Merging
	func() {
		defer func() { recover() }()
		p := f.begin()
		defer p.Close()
		var err error
		m, err = p.PlanMerge(ctx, f.git, f.head, f.head, f.target, mergeEnv)
		f.do(err)
		f.do(p.Merge(ctx, f.git, m))
		f.t.Error("the step did not come")
	}()
	return m
}

func (f *mergeFixture) resume() error {
	f.t.Helper()
	p := f.begin()
	defer p.Close()
	return p.Resume(f.t.Context(), f.git)
}

func TestMergeInterrupted(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"recorded", "applied", "moved"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			f := newMerge(t, mergeBase, ourSide, theirSide)
			f.put(f.dir, layout{"other": "untracked\n"})
			m := f.interrupted(step)
			f.open(true)
			// Every other write is refused until a refresh has finished the move.
			if _, err := BeginPublication(f.state, f.setup.WorkspaceDir, f.setup.Principal, testLabel, f.handle); !errors.Is(err, ErrPending) {
				t.Errorf("publication: %v", err)
			}
			f.do(f.resume())
			f.open(false)
			if now := f.output(f.dir, "rev-parse", "HEAD"); now != m.Commit {
				t.Errorf("HEAD %s, want %s", now, m.Commit)
			}
			if status := f.output(f.dir, "status", "--porcelain"); status != "?? other" {
				t.Errorf("status %q", status)
			}
			f.based()
		})
	}
}

// An edit after an interrupted move cannot be told from a file that Git removed
// or wrote in part, so nothing is changed.
func TestMergeEditAfterInterrupted(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"an edit": "mine\n", "a removed file": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMerge(t, mergeBase, ourSide, theirSide)
			f.interrupted("recorded")
			f.put(f.dir, layout{"b": content})
			before := f.all()
			if err := f.resume(); !errors.Is(err, ErrMergeUnresolved) || f.all() != before {
				t.Errorf("resume: %v", err)
			}
			f.open(true)
		})
	}
}

// HEAD moves only from the commit that was merged.
func TestMergeHeadMoves(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	other := f.output(f.dir, "commit-tree", "-m", "other", "-p", f.head, f.head+"^{tree}")
	ctx := withHooks(t.Context(), hooks{mergeStep: func(now string) {
		if now == "applied" {
			f.plain(f.dir, "update-ref", "HEAD", other)
		}
	}})
	if _, _, err := f.merge(ctx); err == nil || f.output(f.dir, "rev-parse", "HEAD") != other {
		t.Errorf("error %v", err)
	}
	f.open(true)
	if err := f.resume(); !errors.Is(err, ErrMergeUnresolved) {
		t.Errorf("resume: %v", err)
	}
}

func TestMergePathNotUTF8(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the disk takes only UTF-8 names")
	}
	f := newMerge(t, layout{"\xff": "one\n"}, layout{"\xff": "ours\n"}, layout{"\xff": "theirs\n"})
	before := f.all()
	if _, _, err := f.merge(t.Context()); !errors.Is(err, errMergePath) || f.all() != before {
		t.Errorf("error %v", err)
	}
	f.open(false)
}

func TestMergePathUnsafe(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a\u200B", "a\x1bb"} {
		t.Run(strings.ReplaceAll(strings.ReplaceAll(name, "\u200B", "zwsp"), "\x1b", "esc"), func(t *testing.T) {
			t.Parallel()
			f := newMerge(t, layout{name: "one\n"}, layout{name: "ours\n"}, layout{name: "theirs\n"})
			before := f.all()
			if _, _, err := f.merge(t.Context()); !errors.Is(err, errMergeUnsafePath) || f.all() != before {
				t.Errorf("error %v", err)
			}
			f.open(false)
		})
	}
}

// HEAD can be the result of a refresh or of a later publication, but not a commit
// that pr-guard did not make.
func TestMergeOtherHead(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	p := f.begin()
	published := &Pending{Request: contract.PublishRequest{Snapshot: "s", ExpectedTip: "absent"}, Parent: f.head, Commit: f.head}
	f.do(p.Store(published, false))
	p.Close()
	m, _, err := f.merge(t.Context())
	f.do(err)
	report := func(own bool) {
		t.Helper()
		view, err := Look(f.state, f.setup.WorkspaceDir, f.setup.Principal, f.handle)
		f.do(err)
		got, err := view.Report(t.Context(), f.git, "absent", nil)
		f.do(err)
		if own != (len(got.Requirements) == 0) {
			t.Errorf("own %v, but %v", own, got.Requirements)
		}
	}
	report(true)
	f.commitIn(f.dir, layout{"later": "x\n"})
	report(false)

	later := f.output(f.dir, "rev-parse", "HEAD")
	p = f.begin()
	f.do(p.Store(&Pending{Request: published.Request, Parent: m.Commit, Commit: later}, false))
	p.Close()
	report(true)
	f.commitIn(f.dir, layout{"mine": "x\n"})
	report(false)
}

// Git holds the lock of the record while it writes, also if this process is
// killed.
func TestMergeKeepsLock(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("reads the open files of Git")
	}
	f := newMerge(t, mergeBase, ourSide, theirSide)
	bin, err := exec.LookPath("git")
	f.do(err)
	shim := filepath.Join(filepath.Dir(f.state), "shim")
	f.do(os.WriteFile(shim, []byte("#!/bin/sh\ncase \"$*\" in *' read-tree '*|*' update-ref HEAD '*) "+
		"ls -l /proc/$$/fd | grep -c '/workspaces/"+f.handle+"' >>'"+f.marker+"';; esac\nexec '"+bin+"' \"$@\"\n"), 0o700))
	f.git, err = gitcmd.New(shim)
	f.do(err)
	_, _, err = f.merge(t.Context())
	f.do(err)
	if held, err := os.ReadFile(f.marker); string(held) != "1\n1\n" {
		t.Errorf("read-tree and update-ref hold %q, %v", held, err)
	}
}

func TestMergeDamagedRecord(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	for name, change := range map[string]func(*record){
		"merge":     func(r *record) { r.Merge = &Merging{Head: f.head, Commit: "HEAD", Base: f.target} },
		"refreshed": func(r *record) { r.Merge, r.Refreshed = nil, "HEAD" },
		"unpushed":  func(r *record) { r.Refreshed, r.Unpushed = "", "HEAD" },
	} {
		records, err := store.Open(f.state, recordKind)
		f.do(err)
		entry := f.record(f.handle)
		change(&entry)
		lock, err := records.Lock(f.handle)
		f.do(err)
		f.do(lock.Write(recordVersion, entry))
		f.do(lock.Close())
		if _, err := Look(f.state, f.setup.WorkspaceDir, f.setup.Principal, f.handle); !errors.Is(err, errDamaged) {
			t.Errorf("%s: %v", name, err)
		}
		records.Close()
	}
}

func (f *mergeFixture) setLease(end time.Time) time.Time {
	f.t.Helper()
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	rec := f.record(f.handle)
	rec.LeaseEnd = end.UTC()
	lock, err := records.Lock(f.handle)
	f.do(err)
	f.do(lock.Write(recordVersion, rec))
	f.do(lock.Close())
	return rec.LeaseEnd
}

func TestMergeInProgress(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	gitDir := f.output(f.dir, "rev-parse", "--absolute-git-dir")
	f.do(os.Mkdir(filepath.Join(gitDir, "rebase-merge"), 0o700))

	p := f.begin()
	defer p.Close()
	if _, err := p.PlanMerge(t.Context(), f.git, f.head, f.head, f.target, mergeEnv); !errors.Is(err, errInProgress) {
		t.Fatalf("PlanMerge: %v, want %v", err, errInProgress)
	}
	// Even a no-op plan (m.Commit == head) is refused in Merge/move().
	if err := p.Merge(t.Context(), f.git, Merging{Head: f.head, Commit: f.head, Base: f.target}); !errors.Is(err, errInProgress) {
		t.Fatalf("Merge: %v, want %v", err, errInProgress)
	}
	p.Close()
	f.open(false)
	if ref := f.output(f.dir, "for-each-ref", "refs/pr-guard/merge", "refs/pr-guard/commit"); ref != "" {
		t.Fatalf("merge ref left: %q", ref)
	}
}

func TestMergePinsNonWaitingRef(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"recorded", "applied"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			f := newMerge(t, mergeBase, ourSide, theirSide)
			p := f.begin()
			defer p.Close()
			m, err := p.PlanMerge(t.Context(), f.git, f.head, f.head, f.target, mergeEnv)
			f.do(err)
			if m.Waiting() {
				t.Fatal("expected clean merge")
			}
			var seen string
			ctx := withHooks(t.Context(), hooks{mergeStep: func(now string) {
				if now == step {
					seen = f.output(f.dir, "for-each-ref", "--format=%(objectname)", "refs/pr-guard/commit/"+f.handle)
				}
			}})
			err = p.Merge(ctx, f.git, m)
			f.do(err)
			if seen != m.Commit {
				t.Fatalf("at %s: commit ref = %q, want %q", step, seen, m.Commit)
			}
			if ref := f.output(f.dir, "for-each-ref", "refs/pr-guard/merge", "refs/pr-guard/commit"); ref != "" {
				t.Fatalf("merge ref left after completion: %q", ref)
			}
		})
	}

	t.Run("dropped on refusal", func(t *testing.T) {
		t.Parallel()
		f := newMerge(t, mergeBase, ourSide, theirSide)
		p := f.begin()
		defer p.Close()
		m, err := p.PlanMerge(t.Context(), f.git, f.head, f.head, f.target, mergeEnv)
		f.do(err)
		f.put(f.dir, layout{"c": "mine\n"})
		var seen string
		ctx := withHooks(t.Context(), hooks{mergeStep: func(now string) {
			if now == "recorded" {
				seen = f.output(f.dir, "for-each-ref", "--format=%(objectname)", "refs/pr-guard/commit/"+f.handle)
			}
		}})
		err = p.Merge(ctx, f.git, m)
		var blocked *InTheWayError
		if !errors.As(err, &blocked) {
			t.Fatalf("Merge: %v, want InTheWayError", err)
		}
		if seen != m.Commit {
			t.Fatalf("at recorded: commit ref = %q, want %q", seen, m.Commit)
		}
		if ref := f.output(f.dir, "for-each-ref", "refs/pr-guard/merge", "refs/pr-guard/commit"); ref != "" {
			t.Fatalf("merge ref left after refusal: %q", ref)
		}
	})
}

func TestMergeRefusedPreservesLease(t *testing.T) {
	t.Parallel()
	f := newMerge(t, mergeBase, ourSide, theirSide)
	p := f.begin()
	m, err := p.PlanMerge(t.Context(), f.git, f.head, f.head, f.target, mergeEnv)
	f.do(err)
	p.Close()
	wantLease := f.setLease(time.Now().Add(time.Minute))
	f.put(f.dir, layout{"c": "mine\n"})
	p = f.begin()
	err = p.Merge(t.Context(), f.git, m)
	p.Close()
	var blocked *InTheWayError
	if !errors.As(err, &blocked) {
		t.Fatalf("Merge: %v, want InTheWayError", err)
	}
	if got := f.record(f.handle).LeaseEnd; !got.Equal(wantLease) {
		t.Fatalf("LeaseEnd = %v, want %v", got, wantLease)
	}
}
