//go:build unix

package publish

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/sandbox"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

const example = "<<<<<<< ours\none\n=======\ntwo\n>>>>>>> theirs\n"

type fixture struct {
	t    *testing.T
	repo gitcmd.Repo
	git  *gitcmd.Runner
}

func (f *fixture) do(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// plain runs Git without the settings of the machine.
func (f *fixture) plain(dir string, args ...string) string {
	f.t.Helper()
	cmd := sandbox.Git(f.t.Context(), dir, args...)
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.Output()
	f.do(err)
	return string(out)
}

func (f *fixture) run(args ...string) string {
	f.t.Helper()
	return f.plain(f.repo.WorkTree, args...)
}

func (f *fixture) path(name string) string { return filepath.Join(f.repo.WorkTree, name) }

func (f *fixture) write(name, content string) {
	f.t.Helper()
	f.do(os.MkdirAll(filepath.Dir(f.path(name)), 0o700))
	f.do(os.WriteFile(f.path(name), []byte(content), 0o600))
}

func (f *fixture) remove(name string) { f.t.Helper(); f.do(os.RemoveAll(f.path(name))) }

func (f *fixture) link(target, name string) { f.t.Helper(); f.do(os.Symlink(target, f.path(name))) }

// newFixture makes a clone with one detached workspace.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := gitcmd.New(bin)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seed, clone, work := filepath.Join(root, "seed"), filepath.Join(root, "clone.git"), filepath.Join(root, "work")
	f := &fixture{t, gitcmd.Repo{Dir: clone, GitDir: filepath.Join(clone, "worktrees", "work"), WorkTree: seed}, runner}
	f.plain(root, "init", "--quiet", "--template=", "--initial-branch=main", seed)
	for name, content := range map[string]string{"a": "one\n", "d/b": "two\n", "f": "three\n", "doc": example} {
		f.write(name, content)
	}
	f.link("a", "l")
	f.run("add", ".")
	f.run("commit", "--quiet", "-m", "base")
	f.plain(root, "clone", "--quiet", "--bare", "--template=", seed, clone)
	f.plain(clone, "remote", "remove", "origin")
	f.plain(clone, "worktree", "add", "--quiet", "--detach", work)
	f.repo.WorkTree = work
	return f
}

// request is what a client sends after a preview. Spaces separate the paths.
func (f *fixture) request(paths string) contract.PublishRequest {
	f.t.Helper()
	state, err := workspace.Take(f.t.Context(), f.git, f.repo, "absent")
	f.do(err)
	return contract.PublishRequest{ExpectedTip: "absent", Snapshot: state.Snapshot,
		Paths: strings.Fields(paths), Title: "Change files", Body: "# Why\n\nBecause.\n"}
}

// state is what a failed publication must leave as it was.
func (f *fixture) state() string {
	f.t.Helper()
	index, err := os.ReadFile(filepath.Join(f.repo.GitDir, "index"))
	f.do(err)
	return f.run("rev-parse", "HEAD") + string(index)
}

func at(t *testing.T, name string, act func()) {
	step = func(now string) {
		if now == name {
			step = func(string) {}
			act()
		}
	}
	t.Cleanup(func() { step = func(string) {} })
}

// conflict leaves "a" in conflict.
func conflict(f *fixture) { conflictWith(f, func() { f.write("a", "theirs\n") }) }

func conflictWith(f *fixture, theirs func()) {
	f.write("a", "mine\n")
	f.run("stash", "--quiet")
	theirs()
	f.run("commit", "--quiet", "--all", "-m", "next")
	sandbox.Git(f.t.Context(), f.repo.WorkTree, "stash", "pop").Run() // It fails with the conflict.
}

// inExample writes "a" while it is in conflict. The commit has the example in it.
func inExample(content string) func(*fixture) {
	return func(f *fixture) {
		conflictWith(f, func() { f.write("a", example) })
		f.write("a", content)
	}
}

// left writes what remains of a conflict after a partial edit.
func left(content string) func(*fixture) {
	return func(f *fixture) { conflict(f); f.write("a", content) }
}

// Each change with the paths that name it and with what the commit changes.
var changes = map[string]struct {
	change      func(*fixture)
	paths, tree string
}{
	"content, removal, new names": {func(f *fixture) {
		f.write("a", "one\r\n")
		f.write(".gitattributes", "* text eol=lf\n")
		f.remove("d/b")
		f.write("*", "literal\n")
	}, "a d/b .gitattributes *", "A * A .gitattributes M a D d/b"},
	"mode and links": {func(f *fixture) {
		f.do(os.Chmod(f.path("a"), 0o700))
		f.remove("l")
		f.link("f", "l")
		f.remove("f")
		f.link("a", "f")
	}, "a f l", "M a T f M l"},
	"rename and staged content that is not on disk": {func(f *fixture) {
		f.run("mv", "a", "c")
		f.write("f", "staged\n")
		f.run("add", "f")
		f.write("f", "disk\n")
	}, "a c f", "D a A c M f"},
	"a conflict that was resolved, on a branch": {func(f *fixture) {
		f.run("checkout", "--quiet", "-b", "work")
		conflict(f)
		f.write("a", "both\n")
	}, "a", "M a"},
	"file and directory change places": {func(f *fixture) {
		f.remove("f")
		f.write("f/x", "x")
		f.remove("d")
		f.write("d", "d")
	}, "f f/x d d/b", "A d D d/b D f A f/x"},
	"markers that were there, single marker lines, a move": {func(f *fixture) {
		f.write("doc", example+"more\n")
		f.write("n", "Title\n=======\n>>>>>>> quoted mail\n<<<<<<< x\n")
		f.run("mv", "a", "moved")
		f.write("copy", example)
	}, "doc n a moved copy", "D a A copy M doc A moved A n"},
	"markers that were there, in a file that moved and changed": {func(f *fixture) {
		f.run("mv", "doc", "doc2")
		f.write("doc2", "New.\r\n"+strings.ReplaceAll(example, "\n", "\r\n"))
	}, "doc doc2", "D doc A doc2"},
	"a conflict that was resolved, with an example": {inExample("mine\n" + example + example), "a", "M a"},
	"a conflict that was resolved in a new name for a file": {func(f *fixture) {
		conflictWith(f, func() { f.remove("a"); f.write("doc", example+"=======\n") })
		f.remove("doc")
		f.write("a", example+"=======\n")
	}, "a doc", "A a D doc"},
}

// draft builds a commit without moving HEAD.
func (f *fixture) draft(req contract.PublishRequest) (draft, error) {
	f.t.Helper()
	return writer{f.git, f.repo, f.t.TempDir(), []string{"GIT_AUTHOR_NAME=Ada", "GIT_AUTHOR_EMAIL=ada@example.com",
		"GIT_COMMITTER_NAME=Bot", "GIT_COMMITTER_EMAIL=bot@example.com"}}.build(f.t.Context(), req)
}

func edit(f *fixture) { f.write("a", "new\n") }

func TestBuild(t *testing.T) {
	for name, test := range changes {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			test.change(f)
			req := f.request(test.paths)
			before := f.state()
			d, err := f.draft(req)
			f.do(err)
			if f.state() != before {
				t.Error("the index or HEAD changed")
			}
			branch := "HEAD"
			if strings.Contains(name, "on a branch") {
				branch = "refs/heads/work"
			}
			if d.branch != branch || d.head != strings.TrimSpace(f.run("rev-parse", "HEAD")) {
				t.Errorf("branch %q, head %q", d.branch, d.head)
			}
			diff := strings.Fields(f.run("diff", "--no-renames", "--name-status", "HEAD", d.commit))
			if got := strings.Join(diff, " "); got != test.tree {
				t.Errorf("tree %q, want %q", got, test.tree)
			}
			want := "Ada <ada@example.com>|Bot <bot@example.com>|Change files\n\n# Why\n\nBecause.\n\n"
			if got := f.run("log", "-1", "--format=%an <%ae>|%cn <%ce>|%B", d.commit); got != want {
				t.Errorf("commit %q", got)
			}
		})
	}
}

func TestBuildRefused(t *testing.T) {
	for name, test := range map[string]struct {
		change      func(*fixture)
		paths, want string
		act         func(*fixture)                           // Before the files are hashed.
		late        func(*fixture, *contract.PublishRequest) // After the preview.
	}{
		"a nested repository": {change: func(f *fixture) { edit(f); f.run("init", "--quiet", "--template=", "n") }, paths: "a",
			want: `nested repository, move or remove it first: "n/.git"`},
		"edit after the preview": {change: edit, paths: "a", want: ErrStale.Error(),
			late: func(f *fixture, _ *contract.PublishRequest) { f.write("a", "later") }},
		"another remote tip": {change: edit, paths: "a", want: ErrStale.Error(),
			late: func(_ *fixture, req *contract.PublishRequest) { req.ExpectedTip = strings.Repeat("1", 40) }},
		"no paths": {change: edit, paths: "a", want: "needs paths",
			late: func(_ *fixture, req *contract.PublishRequest) { req.Paths = nil }},
		"no title": {change: edit, paths: "a", want: "a title",
			late: func(_ *fixture, req *contract.PublishRequest) { req.Title = "" }},
		"hidden behind a staged change": {change: func(f *fixture) {
			f.write("a", "staged\n")
			f.run("add", "a")
			f.run("update-index", "--assume-unchanged", "a")
			f.write("a", "hidden\n")
		}, paths: "a", want: `hides its change: "a"`},
		"conflict without its start": {change: left("theirs\n=======\nmine\n>>>>>>> x\n"),
			paths: "a", want: `markers are left in "a"`},
		"conflict without its middle": {change: left("<<<<<<< x\ntheirs\nmine\n>>>>>>> x\n"),
			paths: "a", want: `markers are left in "a"`},
		"conflict without its end": {change: left("<<<<<<< x\ntheirs\n=======\nmine\n"),
			paths: "a", want: `markers are left in "a"`},
		"conflict base line": {change: left("theirs\n||||||| base\nmine\n"),
			paths: "a", want: `markers are left in "a"`},
		"not named":    {change: func(f *fixture) { edit(f); f.write("n", "n") }, paths: "a", want: `not named: "n"`},
		"not a change": {change: edit, paths: "a f", want: `not a change: "f"`},
		"nothing to commit": {change: func(f *fixture) { edit(f); f.run("add", "a"); f.write("a", "one\n") },
			paths: "a", want: "no change"},
		"hidden": {change: func(f *fixture) { f.run("update-index", "--assume-unchanged", "a"); edit(f) },
			paths: "a", want: `hides its change: "a"`},
		"below a link": {change: func(f *fixture) { f.remove("d"); f.write("e/b", "two\n"); f.link("e", "d") },
			paths: "d d/b e/b", want: `symbolic link: "d/b"`},
		"markers": {change: func(f *fixture) { f.write("a", example) }, paths: "a", want: `markers are left in "a"`},
		"another conflict in place of the example": {change: func(f *fixture) {
			f.write("doc", strings.Replace(example, "two", "three", 1))
		}, paths: "doc", want: `markers are left in "doc"`},
		"a conflict with the lines of the example": {change: inExample(strings.Replace(example, "two", "theirs", 1)),
			paths: "a", want: `markers are left in "a"`},
		"a part of the example": {change: inExample(strings.TrimSuffix(example, ">>>>>>> theirs\n")),
			paths: "a", want: `markers are left in "a"`},
		"a conflict around the example": {change: inExample("<<<<<<< x\n" + example),
			paths: "a", want: `markers are left in "a"`},
		"name that Git skips": {change: func(f *fixture) { f.write("git~1", "x") }, paths: "git~1", want: "does not accept"},
		"edit before the hash": {change: edit, paths: "a", want: ErrStale.Error(),
			act: func(f *fixture) { f.write("a", "later") }},
		"mode before the hash": {change: edit, paths: "a", want: ErrStale.Error(),
			act: func(f *fixture) { f.do(os.Chmod(f.path("a"), 0o700)) }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			test.change(f)
			req := f.request(test.paths)
			if test.late != nil {
				test.late(f, &req)
			}
			before := f.state()
			if test.act != nil {
				at(t, "hash", func() { test.act(f) })
			}
			if _, err := f.draft(req); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error %v, want %q", err, test.want)
			}
			if f.state() != before {
				t.Error("the index or HEAD changed")
			}
		})
	}
}
