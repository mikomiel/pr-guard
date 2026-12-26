//go:build unix

package hook

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/sandbox"
)

// The commits of the fixture: base, then add and removal on main, side from
// base, and merge, which adds a file of its own. add moves gone to z. bad has a path that is not text.
const history = `commit refs/heads/base
mark :1
committer a <a@example.com> 1 +0000
data 4
base
M 100644 inline gone
data 2
g
commit refs/heads/add
mark :2
committer a <a@example.com> 2 +0000
data 3
add
from :1
M 100644 inline .gitattributes
data 36
* text eol=lf filter=x export-ignore
M 100644 inline A.txt
data 5
one` + "\r\x00" + `
M 100755 inline a.txt
data 4
two
M 120000 inline link
data 6
../out
M 160000 1111111111111111111111111111111111111111 module
M 100644 inline secret
data 6
token
M 100644 inline z
data 2
g
D gone
commit refs/heads/removal
mark :3
committer a <a@example.com> 3 +0000
data 7
removal
from :2
D secret
commit refs/heads/side
mark :4
committer a <a@example.com> 4 +0000
data 4
side
from :1
M 100644 inline side
data 2
s
commit refs/heads/merge
committer a <a@example.com> 5 +0000
data 5
merge
from :3
merge :4
M 100644 inline side
data 2
s
M 100644 inline evil
data 2
e
commit refs/heads/bad
committer a <a@example.com> 6 +0000
data 3
bad
from :1
M 100644 inline "\377"
data 2
x
`

type fixture struct {
	*Runner
	t   *testing.T
	out string // For the scripts, which get it as OUT.
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	git, err := gitcmd.New(path)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{&Runner{Git: git, Repo: filepath.Join(root, "clone.git"), Dir: filepath.Join(root, "checks")},
		t, filepath.Join(root, "out")}
	if err := os.Mkdir(f.out, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OUT", f.out)
	f.git("", "init", "--quiet", "--bare", "--template=", f.Repo)
	// On macOS, init sets it to true, and then fast-import treats A.txt as a.txt.
	f.git("", "config", "core.ignorecase", "false")
	f.git(history, "fast-import", "--quiet")
	return f
}

func (f *fixture) git(stdin string, args ...string) string {
	f.t.Helper()
	cmd := sandbox.Git(f.t.Context(), filepath.Dir(f.Repo), append([]string{"--git-dir=" + f.Repo}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) ids(names ...string) (ids []string) {
	for _, name := range names {
		ids = append(ids, f.git("", "rev-parse", name))
	}
	return ids
}

func TestContent(t *testing.T) {
	f := newFixture(t)
	ids := f.ids("add", "removal", "side", "merge", "base")
	// A replace ref would show other content to a plain Git.
	f.git("", "replace", f.git("", "rev-parse", "add:secret"), f.git("", "rev-parse", "add:a.txt"))
	var req request
	dir := t.TempDir()
	if err := f.fill(t.Context(), dir, ids, &req); err != nil || len(req.Commits) != 5 {
		t.Fatal(req, err)
	}
	read := func(name string) string {
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	// Each change as "path mode content". A submodule has its commit instead.
	want := [][]string{
		{".gitattributes 100644 * text eol=lf filter=x export-ignore", "A.txt 100644 one\r\x00", "a.txt 100755 two\n",
			"gone 000000 ", "link 120000 ../out", "module 160000 " + strings.Repeat("1", 40), "secret 100644 token\n", "z 100644 g\n"},
		{"secret 000000 "},
		{"side 100644 s\n"},
		{"evil 100644 e\n"}, // side comes from a parent.
		{"gone 100644 g\n"}, // The first commit.
	}
	for i, c := range req.Commits {
		var got []string
		for _, file := range c.Changes {
			content := ""
			if file.Mode == "160000" {
				content = file.ID
			}
			if file.File != "" {
				content = read(file.File)
			}
			got = append(got, file.Path+" "+file.Mode+" "+content)
		}
		if !slices.Equal(got, want[i]) {
			t.Errorf("commit %d: %q", i, got)
		}
		if raw := f.git("", "cat-file", "commit", ids[i]); c.ID != ids[i] || strings.TrimSpace(read(c.File)) != raw {
			t.Errorf("commit %d is not the object", i)
		}
	}
}

func TestContentThatCannotBeChecked(t *testing.T) {
	f := newFixture(t)
	oldBytes, oldChanges := maxBytes, maxChanges
	t.Cleanup(func() { maxBytes, maxChanges = oldBytes, oldChanges })
	add := f.ids("add")
	for _, test := range []struct {
		name, err      string
		ids            []string
		bytes, changes int // 0 keeps the limit.
	}{
		{name: "path", ids: f.ids("bad"), err: "UTF-8"},
		{name: "size", ids: add, bytes: 10, err: "too large"},
		{name: "size of all", ids: add, bytes: 36, err: "too large"}, // As much as the largest file.
		{name: "changes", ids: add, changes: 6, err: "too many files"},
		{name: "unknown commit", ids: []string{strings.Repeat("2", 40)}, err: "missing"},
		{name: "not an ID", ids: []string{"main"}, err: "full commit ID"},
		{name: "no commit", err: "no commits"},
		{name: "too many commits", ids: make([]string, maxCommits+1), err: "too many"},
		{name: "repeated", ids: []string{add[0], add[0]}, err: "repeated"},
	} {
		maxBytes, maxChanges = cmp.Or(test.bytes, oldBytes), cmp.Or(test.changes, oldChanges)
		err := f.fill(t.Context(), t.TempDir(), test.ids, &request{})
		if err == nil || !strings.Contains(err.Error(), test.err) {
			t.Errorf("%s: %v", test.name, err)
		}
	}
}
