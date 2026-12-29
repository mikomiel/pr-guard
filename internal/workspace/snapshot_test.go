//go:build unix

package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/sandbox"
)

type fixture struct {
	t    *testing.T
	repo gitcmd.Repo
	git  *gitcmd.Runner
}

// newFixture makes a clone with one workspace that has the files a, d/b and l.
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
	f.write("a", "one\n")
	f.write("d/b", "two\n")
	f.do(os.Symlink("a", filepath.Join(seed, "l")))
	f.plain(seed, "add", ".")
	f.plain(seed, "commit", "--quiet", "-m", "base")
	f.plain(root, "clone", "--quiet", "--bare", "--template=", seed, clone)
	f.plain(clone, "remote", "remove", "origin")
	f.plain(clone, "worktree", "add", "--quiet", "--detach", work)
	f.repo.WorkTree = work
	return f
}

func (f *fixture) do(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// command runs Git without the settings of the machine.
func (f *fixture) command(dir string, args ...string) *exec.Cmd {
	cmd := sandbox.Git(f.t.Context(), dir, args...)
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	return cmd
}

func (f *fixture) plain(dir string, args ...string) {
	f.t.Helper()
	if out, err := f.command(dir, args...).CombinedOutput(); err != nil {
		f.t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func (f *fixture) run(args ...string) { f.t.Helper(); f.plain(f.repo.WorkTree, args...) }

func (f *fixture) path(name string) string { return filepath.Join(f.repo.WorkTree, name) }

func (f *fixture) write(name, content string) {
	f.t.Helper()
	f.do(os.MkdirAll(filepath.Dir(f.path(name)), 0700))
	f.do(os.WriteFile(f.path(name), []byte(content), 0600))
}

func (f *fixture) commit(name, content string) {
	f.t.Helper()
	f.write(name, content)
	f.run("add", name)
	f.run("commit", "--quiet", "-m", "next")
}

func (f *fixture) remove(name string) { f.t.Helper(); f.do(os.Remove(f.path(name))) }

func (f *fixture) take(tip string) (State, error) {
	return Take(f.t.Context(), f.git, f.repo, tip)
}

func list(s State) string {
	var out []string
	for _, c := range s.Changes {
		out = append(out, c.Status+c.Path)
		if c.From != "" {
			out[len(out)-1] += "<" + c.From
		}
	}
	return strings.Join(out, "|")
}

func TestChanges(t *testing.T) {
	odd := "-x \"q\" line"
	for name, test := range map[string]struct {
		change func(*fixture)
		want   string
	}{
		"clean":    {func(*fixture) {}, ""},
		"content":  {func(f *fixture) { f.write("a", "new\n") }, " Ma"},
		"mode":     {func(f *fixture) { f.do(os.Chmod(f.path("a"), 0700)) }, " Ma"},
		"link":     {func(f *fixture) { f.remove("l"); f.do(os.Symlink("d/b", f.path("l"))) }, " Ml"},
		"type":     {func(f *fixture) { f.remove("l"); f.write("l", "a") }, " Tl"},
		"deleted":  {func(f *fixture) { f.remove("a") }, " Da"},
		"staged":   {func(f *fixture) { f.write("a", "new\n"); f.run("add", "a"); f.write("a", "one\n") }, "MMa"},
		"intent":   {func(f *fixture) { f.write("n", "n\n"); f.run("add", "-N", "n") }, "AMn"},
		"unstaged": {func(f *fixture) { f.run("rm", "--quiet", "--cached", "a") }, "D a|??a"},
		"empty is no rename": {func(f *fixture) {
			f.commit("e", "")
			f.run("rm", "--quiet", "e")
			f.write("n", "")
			f.run("add", "-N", "n")
		}, "D e|A n"},
		"renamed": {func(f *fixture) { f.run("mv", "a", "c") }, "R c<a"},
		"case":    {func(f *fixture) { f.run("mv", "a", "A") }, "R A<a"},
		"case on disk": {func(f *fixture) {
			f.run("config", "core.ignorecase", "true")
			f.do(os.Rename(f.path("a"), f.path("A")))
		}, "??A| Da"},
		"names": {func(f *fixture) { f.write(odd, "x") }, "??" + odd},
		"directory is a link": {func(f *fixture) {
			f.do(os.Rename(f.path("d"), f.path("e")))
			f.do(os.Symlink("e", f.path("d")))
		}, "??d| Dd/b|??e/b"},
		"ignored": {func(f *fixture) {
			f.write(".gitignore", "*.log\nout/\n")
			f.write("x.log", "x")
			f.write("out/.git/x", "x")
			f.do(syscall.Mkfifo(f.path("pipe"), 0600))
		}, "??.gitignore"},
		"assume-unchanged": {func(f *fixture) { f.run("update-index", "--assume-unchanged", "a"); f.write("a", "new\n") }, " Ma"},
		"skip-worktree":    {func(f *fixture) { f.run("update-index", "--skip-worktree", "a"); f.write("a", "new\n") }, " Ma"},
		"attributes": {func(f *fixture) {
			f.write(".gitattributes", "* text eol=lf\n")
			f.write("a", "one\r\n")
		}, "??.gitattributes| Ma"},
		"replace ref": {func(f *fixture) {
			f.write("a", "new\n")
			f.run("add", "a")
			f.run("replace", "HEAD:a", ":a")
		}, "M a"},
		"conflict": {func(f *fixture) {
			f.commit("a", "left\n")
			f.run("checkout", "--quiet", "-b", "right", "HEAD~")
			f.commit("a", "right\n")
			f.command(f.repo.WorkTree, "merge", "HEAD@{2}").Run() // It fails with the conflict.
		}, "UUa"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			before, err := f.take("absent")
			f.do(err)
			test.change(f)
			index, err := os.ReadFile(filepath.Join(f.repo.GitDir, "index"))
			f.do(err)
			got, err := f.take("absent")
			f.do(err)
			if list(got) != test.want {
				t.Fatalf("changes %q, want %q", list(got), test.want)
			}
			if (got.Snapshot == before.Snapshot) != (test.want == "") ||
				!regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(got.Snapshot) {
				t.Fatalf("snapshot %s after %s", got.Snapshot, before.Snapshot)
			}
			after, err := os.ReadFile(filepath.Join(f.repo.GitDir, "index"))
			f.do(err)
			if !slices.Equal(index, after) {
				t.Fatal("the index changed")
			}
			response := contract.Preview(t.Context(), func(context.Context, contract.PreviewRequest) contract.Response {
				return contract.Response{Version: 1, Outcome: contract.OK, Data: contract.Report{
					Workspace: contract.Workspace{Handle: "work", Repository: "sample", Base: got.Head},
					Snapshot:  got.Snapshot, Changes: got.Changes, Requirements: []contract.Requirement{},
				}}
			}, 1, json.RawMessage(`{"handle":"work"}`))
			if response.Outcome != contract.OK {
				t.Fatalf("the contract refuses %v", got.Changes)
			}
		})
	}
}

// The snapshot also changes where the list of changes stays the same.
func TestSnapshotFollowsState(t *testing.T) {
	f := newFixture(t)
	seen := map[string]string{}
	for _, step := range []struct {
		name, tip string
		change    func()
	}{
		{"clean", "absent", func() {}},
		{"tip", strings.Repeat("1", 40), func() {}},
		{"content", "absent", func() { f.write("a", "new\n") }},
		{"other content", "absent", func() { f.write("a", "newer\n") }},
		{"staged", "absent", func() { f.run("add", "a") }},
		{"untracked", "absent", func() { f.write("n", "n\n") }},
		{"other untracked content", "absent", func() { f.write("n", "m\n") }},
		{"staged and on disk", "absent", func() { f.write("a", "disk\n") }},
		{"only the index", "absent", func() { f.write("a", "other\n"); f.run("add", "a"); f.write("a", "disk\n") }},
		{"commit", "absent", func() { f.run("commit", "--quiet", "-m", "next") }},
		{"same files, other commit", "absent", func() { f.run("commit", "--quiet", "--allow-empty", "-m", "empty") }},
	} {
		step.change()
		got, err := f.take(step.tip)
		f.do(err)
		if other, ok := seen[got.Snapshot]; ok {
			t.Errorf("%q has the snapshot of %q", step.name, other)
		}
		seen[got.Snapshot] = step.name
	}
}

func TestRefused(t *testing.T) {
	const pointer = lfsPointer + "v1\noid sha256:00\nsize 1\n"
	const attribute = "*.bin filter=lfs\n"
	submodule := func(f *fixture) {
		f.run("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",sub")
		f.run("commit", "--quiet", "-m", "sub")
		f.do(os.Mkdir(f.path("sub"), 0700))
		clean, err := f.take("absent")
		f.do(err)
		if list(clean) != "" {
			f.t.Fatalf("an empty submodule: %q", list(clean))
		}
	}
	for name, test := range map[string]struct {
		change func(*fixture)
		want   string
	}{
		"own repository":     {func(f *fixture) { f.remove(".git"); f.write(".git/x", "x") }, "was replaced"},
		"submodule content":  {func(f *fixture) { submodule(f); f.write("sub/x", "x") }, "submodules with content"},
		"submodule checkout": {func(f *fixture) { submodule(f); f.run("init", "--quiet", "--template=", "sub") }, "submodule has a repository"},
		"submodule removed":  {func(f *fixture) { submodule(f); f.remove("sub") }, "changes to submodules"},
		"LFS changed":        {func(f *fixture) { f.commit("p", pointer); f.write("p", "real") }, "LFS"},
		"LFS removed":        {func(f *fixture) { f.commit("p", pointer); f.remove("p") }, "LFS"},
		"LFS added":          {func(f *fixture) { f.write("p", pointer) }, "LFS"},
		"LFS attribute":      {func(f *fixture) { f.commit(".gitattributes", attribute); f.write("x.bin", "x") }, "LFS"},
		"LFS tracked later": {func(f *fixture) {
			f.commit(".gitattributes", "* text\n")
			f.commit("m.bin", "raw")
			f.write(".gitattributes", "* text\n"+attribute)
			f.write("m.bin", "changed")
		}, "LFS"},
		"LFS raw file": {func(f *fixture) {
			f.commit("m.bin", "raw")
			f.commit(".gitattributes", attribute)
			f.write("m.bin", "changed")
		}, "LFS"},
		"LFS late in a large file": {func(f *fixture) {
			f.commit(".gitattributes", strings.Repeat("# x\n", maxSmall/4+1)+attribute)
			f.write("n.bin", "x")
		}, "LFS"},
		"LFS too large to check": {func(f *fixture) {
			f.write(".gitattributes", strings.Repeat("# x\n", maxSmall/4+1)+attribute)
		}, "LFS"},
		"LFS new attribute": {func(f *fixture) { f.write(".gitattributes", attribute) }, "LFS"},
		"LFS attribute gone": {func(f *fixture) {
			f.commit(".gitattributes", attribute)
			f.remove(".gitattributes")
			f.write("x.bin", "x")
		}, "LFS"},
		"long path": {func(f *fixture) {
			root, err := os.OpenRoot(f.repo.WorkTree)
			f.do(err)
			defer root.Close()
			f.do(root.MkdirAll(strings.Repeat(strings.Repeat("x", 200)+"/", 21), 0700))
		}, "too long"},
		"sparse": {func(f *fixture) { f.run("update-index", "--skip-worktree", "a"); f.remove("a") }, "sparse"},
		"not UTF-8": {func(f *fixture) {
			if os.WriteFile(f.path("\xff"), nil, 0600) != nil {
				f.t.Skip("the disk refuses the name")
			}
		}, "UTF-8"},
		"control":              {func(f *fixture) { f.write("a\nb", "x") }, "control or invisible"},
		"control esc":          {func(f *fixture) { f.write("a\x1bb", "x") }, "control or invisible"},
		"bidi":                 {func(f *fixture) { f.write("a\u202Eb", "x") }, "control or invisible"},
		"nested git invisible": {func(f *fixture) { f.write("n/.git/a\u200B", "x") }, "control or invisible"},
		"pipe":                 {func(f *fixture) { f.remove("a"); f.do(syscall.Mkfifo(f.path("a"), 0600)) }, "not a file"},
		"unreadable":           {func(f *fixture) { unreadable(f, "a") }, "cannot read"},
		"unreadable directory": {func(f *fixture) { f.write("new/x", "x"); unreadable(f, "new") }, "cannot read the directory"},
		"fsmonitor":            {func(f *fixture) { f.run("config", "core.fsmonitor", "true") }, "does not allow"},
		"filter":               {func(f *fixture) { f.run("config", "filter.x.clean", "false") }, "does not allow"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			test.change(f)
			_, err := f.take("absent")
			var refusal Refusal
			if !errors.As(err, &refusal) || !strings.Contains(string(refusal), test.want) {
				t.Fatalf("got %v, want a refusal with %q", err, test.want)
			}
		})
	}
}

func unreadable(f *fixture, name string) {
	if os.Geteuid() == 0 {
		f.t.Skip("root reads every file")
	}
	f.do(os.Chmod(f.path(name), 0))
	f.t.Cleanup(func() { os.Chmod(f.path(name), 0700) })
}

// Each change happens right after pr-guard has read the file.
func TestChangeWhileRead(t *testing.T) {
	for name, change := range map[string]func(*fixture){
		"file that was read": func(f *fixture) { f.write("a", "later\n") },
		"new file":           func(f *fixture) { f.write("z", "z") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			done := false
			afterRead = func(path string) {
				if path == "a" && !done {
					done = true
					change(f)
				}
			}
			t.Cleanup(func() { afterRead = func(string) {} })
			if _, err := f.take("absent"); !errors.Is(err, errChanged) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// A file larger than the part that is kept in memory has the ID that Git gives it.
func TestLargeFile(t *testing.T) {
	f := newFixture(t)
	f.write("big", strings.Repeat("x", 3*maxSmall+1))
	f.run("add", "big")
	got, err := f.take("absent")
	f.do(err)
	if list(got) != "A big" {
		t.Fatalf("changes %q", list(got))
	}
}

// A repository that uses LFS can still change its other files.
func TestOtherFilesBesideLFS(t *testing.T) {
	f := newFixture(t)
	f.commit(".gitattributes", "*.bin filter=lfs\n")
	f.write("new", "x")
	f.write("a", "new\n")
	got, err := f.take("absent")
	f.do(err)
	if list(got) != " Ma|??new" {
		t.Fatalf("changes %q", list(got))
	}
}

// More than the output limit is replaced, in large objects and in small ones.
func TestLargeChange(t *testing.T) {
	for name, test := range map[string]struct{ files, size int }{
		"large objects":   {300, 60_000},
		"many small ones": {17_000, 1000},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			for i := range test.files {
				f.write(fmt.Sprintf("m/%05d", i), fmt.Sprintf("%0*d", test.size, i))
			}
			f.run("add", "m")
			f.run("commit", "--quiet", "-m", "many")
			f.do(os.RemoveAll(f.path("m")))
			got, err := f.take("absent")
			f.do(err)
			if len(got.Changes) != test.files {
				t.Fatalf("%d changes", len(got.Changes))
			}
		})
	}
}

// Each of the seven sets of stages has its own pair.
func TestConflictPairs(t *testing.T) {
	f := newFixture(t)
	id, err := f.command(f.repo.WorkTree, "rev-parse", "HEAD:a").Output()
	f.do(err)
	var info strings.Builder
	for stages := 1; stages < 8; stages++ {
		for stage := 1; stage < 4; stage++ {
			if stages&(1<<(stage-1)) != 0 {
				fmt.Fprintf(&info, "100644 %s %d\tc%d\n", strings.TrimSpace(string(id)), stage, stages)
			}
		}
	}
	cmd := f.command(f.repo.WorkTree, "update-index", "--index-info")
	cmd.Stdin = strings.NewReader(info.String())
	f.do(cmd.Run())
	got, err := f.take("absent")
	f.do(err)
	if want := "DDc1|AUc2|UDc3|UAc4|DUc5|AAc6|UUc7"; list(got) != want {
		t.Fatalf("changes %q, want %q", list(got), want)
	}
}

// Two passes can read the same mix of two states. The times still differ.
func TestSameChangeInBothPasses(t *testing.T) {
	f := newFixture(t)
	writes := int64(0)
	set := func(name, content string) {
		f.write(name, content)
		writes++
		f.do(os.Chtimes(f.path(name), time.Unix(writes, 0), time.Unix(writes, 0)))
	}
	both := func(content string) { set("a", content); set("d/b", content) }
	both("1\n")
	afterRead = func(path string) {
		switch path {
		case "a":
			both("2\n")
		case "d/b":
			both("1\n")
		}
	}
	t.Cleanup(func() { afterRead = func(string) {} })
	if _, err := f.take("absent"); !errors.Is(err, errChanged) {
		t.Fatalf("got %v", err)
	}
}

// The files of a nested repository are changes like others. What is in its
// ".git" is one change, and every file of it is part of the snapshot.
func TestNested(t *testing.T) {
	f := newFixture(t)
	f.run("init", "--quiet", "--template=", "n")
	f.write("n/x", "x")
	f.write("n/.git/y/.git", "inner")
	first, err := f.take("absent")
	f.do(err)
	if got := list(first); got != "??n/.git|??n/x" {
		t.Errorf("changes: %q", got)
	}
	if !slices.Equal(first.Nested, []string{"n/.git"}) || first.Hidden["n/.git/HEAD"].Mode == "" ||
		first.Hidden["n/.git/y/.git"].Mode == "" || len(first.Files) != 1 {
		t.Error(first.Nested, first.Hidden, first.Files)
	}
	f.write("n/.git/description", "another")
	second, err := f.take("absent")
	f.do(err)
	if second.Snapshot == first.Snapshot {
		t.Error("a hidden file is not in the snapshot")
	}
	// Git reports no ignored file in it. pr-guard shows them instead of hiding them.
	f.write(".gitignore", "*.log\nout/\n")
	f.write("a.log", "x")
	f.write("n/a.log", "x")
	f.write("n/out/b", "x")
	ignored, err := f.take("absent")
	f.do(err)
	if got := list(ignored); got != "??.gitignore|??n/.git|??n/a.log|??n/out/b|??n/x" {
		t.Errorf("changes: %q", got)
	}
	f.write(".gitignore", "n/\n")
	ignored, err = f.take("absent")
	f.do(err)
	if got := list(ignored); got != "??.gitignore|??a.log" || len(ignored.Nested) != 0 {
		t.Errorf("changes: %q, %q", got, ignored.Nested)
	}
	f.remove(".gitignore")
	f.remove("a.log")
	// Also an empty one is reported, so that no removal takes it silently.
	f.do(os.RemoveAll(f.path("n")))
	f.do(os.MkdirAll(f.path("d/.GIT"), 0o700))
	empty, err := f.take("absent")
	f.do(err)
	if got := list(empty); got != "??d/.GIT" {
		t.Errorf("changes: %q", got)
	}
	f.do(os.RemoveAll(f.path("d/.GIT")))
	without, err := f.take("absent")
	f.do(err)
	if without.Snapshot == empty.Snapshot {
		t.Error("an empty one is not in the snapshot")
	}
}

func TestLimits(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	root, err := os.OpenRoot(f.repo.WorkTree)
	f.do(err)
	defer root.Close()
	r := &reader{ctx: ctx, root: root}
	if _, _, err := r.walk(nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("walk: %v", err)
	}
	if _, err := (stoppable{ctx, strings.NewReader("x")}).Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Errorf("read: %v", err)
	}
	old := maxEntries
	maxEntries = 2
	t.Cleanup(func() { maxEntries = old })
	if _, err := f.take("absent"); err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Errorf("entries: %v", err)
	}
}
