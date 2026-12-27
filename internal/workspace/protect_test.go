//go:build unix

package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/sandbox"
)

// layout maps a path to its content. "->x" is a link to x and "sub" is a
// submodule. On disk, a path that ends in "/" is an empty directory.
type layout = map[string]string

type protectCase struct {
	from, to, disk layout
	// The obstacles, "?" for untracked and "M" for tracked. Empty means that the
	// move runs.
	want string
	// Added to the index. The disk then has the content of from again.
	staged []string
	// Left unmerged in the index.
	conflict []string
	// Taken out of the index, the disk stays.
	removed []string
	discard []string
}

type mover struct {
	t    *testing.T
	git  *gitcmd.Runner
	repo gitcmd.Repo
}

func (m *mover) plain(stdin string, env []string, args ...string) string {
	m.t.Helper()
	cmd := sandbox.Git(m.t.Context(), m.repo.Dir, args...)
	cmd.Env = append(append(cmd.Env, "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"), env...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		m.t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// tree writes a tree without a work tree, so that any names work on any disk.
func (m *mover) tree(content layout) string {
	m.t.Helper()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(m.t.TempDir(), "index")}
	var lines strings.Builder
	for name, data := range content {
		mode, id := "100644", strings.Repeat("1", 40)
		if target, ok := strings.CutPrefix(data, "->"); ok {
			mode, data = "120000", target
		}
		if data == "sub" {
			mode = submodule
		} else {
			id = m.plain(data, nil, "hash-object", "-w", "--stdin")
		}
		lines.WriteString(mode + " " + id + "\t" + name + "\x00")
	}
	m.plain(lines.String(), env, "update-index", "-z", "--index-info")
	return m.plain("", env, "write-tree")
}

// newMover makes a clone with a workspace at the tree of from.
func newMover(t *testing.T, from layout) (*mover, string) {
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
	clone, work := filepath.Join(root, "clone.git"), filepath.Join(root, "work")
	m := &mover{t, runner, gitcmd.Repo{Dir: root}}
	m.plain("", nil, "init", "--quiet", "--bare", "--template=", clone)
	m.repo = gitcmd.Repo{Dir: clone, GitDir: filepath.Join(clone, "worktrees", "work"), WorkTree: work}
	commit := m.plain("", nil, "commit-tree", "-m", "from", m.tree(from))
	m.plain("", nil, "worktree", "add", "--quiet", "--detach", work, commit)
	return m, commit
}

func (m *mover) write(disk layout) {
	m.t.Helper()
	for _, name := range slices.Sorted(maps.Keys(disk)) {
		data, full := disk[name], filepath.Join(m.repo.WorkTree, name)
		err := os.MkdirAll(filepath.Dir(full), 0700)
		switch target, link := strings.CutPrefix(data, "->"); {
		case err != nil:
		case strings.HasSuffix(name, "/"):
			err = os.MkdirAll(full, 0700)
		default:
			// What is there makes way, also a directory of tracked files.
			err = os.RemoveAll(full)
			if link && err == nil {
				err = os.Symlink(target, full)
			} else if data != "" && err == nil {
				err = os.WriteFile(full, []byte(data), 0600)
			}
		}
		if err != nil {
			m.t.Fatal(err)
		}
	}
}

// unmerge leaves a conflict on a path, with the content of from on both sides.
func (m *mover) unmerge(from, path string) {
	m.t.Helper()
	id := m.plain("", nil, "rev-parse", from+":"+path)
	stages := "0 " + strings.Repeat("0", 40) + "\t" + path + "\n100644 " + id + " 2\t" + path + "\n100644 " + id + " 3\t" + path + "\n"
	m.plain(stages, []string{"GIT_INDEX_FILE=" + filepath.Join(m.repo.GitDir, "index")}, "update-index", "--index-info")
}

func (m *mover) index() string {
	m.t.Helper()
	return m.plain("", []string{"GIT_INDEX_FILE=" + filepath.Join(m.repo.GitDir, "index")}, "ls-files", "--stage")
}

// read returns everything below dir, with the content of each file.
func read(t *testing.T, dir string) layout {
	t.Helper()
	got := layout{}
	err := filepath.WalkDir(dir, func(full string, d fs.DirEntry, err error) error {
		if err != nil || full == dir || full == filepath.Join(dir, ".git") {
			return err
		}
		name, err := filepath.Rel(dir, full)
		switch {
		case err != nil:
		case d.IsDir():
			got[name+"/"] = ""
		case d.Type() == fs.ModeSymlink:
			var target string
			target, err = os.Readlink(full)
			got[name] = "->" + target
		default:
			var data []byte
			data, err = os.ReadFile(full)
			got[name] = string(data)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// foldsCase says whether the disk takes "a" and "A" for one name.
func foldsCase(t *testing.T) bool {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Lstat(filepath.Join(dir, "A"))
	return err == nil
}

func TestApply(t *testing.T) {
	outside := t.TempDir()
	a := layout{".gitignore": "ign*\n", "a": "one\n"}
	with := func(more layout) layout {
		all := maps.Clone(a)
		maps.Copy(all, more)
		return all
	}
	odd := "ign -x \"q\" [*]\n\tł"
	cases := map[string]protectCase{
		"ignored":         {from: a, to: with(layout{"ign": "new"}), disk: layout{"ign": "mine"}, want: "?ign"},
		"ignored, equal":  {from: a, to: with(layout{"ign": "new"}), disk: layout{"ign": "new"}, want: "?ign"},
		"untracked":       {from: a, to: with(layout{"u": "new"}), disk: layout{"u": "mine"}, want: "?u"},
		"special name":    {from: a, to: with(layout{odd: "new"}), disk: layout{odd: "mine"}, want: "?" + odd},
		"file for a dir":  {from: a, to: with(layout{"ign/x": "new"}), disk: layout{"ign": "mine"}, want: "?ign"},
		"dir for a file":  {from: a, to: with(layout{"d": "new"}), disk: layout{"d/s/ign": "mine"}, want: "?d/s/ign"},
		"tracked dir":     {from: with(layout{"d/b": "b"}), to: with(layout{"d": "new"}), disk: layout{"d/ign": "mine"}, want: "?d/ign"},
		"link for a dir":  {from: a, to: with(layout{"ign/x": "new"}), disk: layout{"ign": "->" + outside}, want: "?ign"},
		"link for a file": {from: a, to: with(layout{"ign": "new"}), disk: layout{"ign": "->" + outside + "/x"}, want: "?ign"},
		"tracked dir is a link": {from: with(layout{"d/b": "b"}), to: with(layout{"d/b": "new"}),
			disk: layout{"d": "->" + outside}, want: "?d"},
		"nested repository": {from: a, to: with(layout{"n/x": "new"}), disk: layout{"n/.git/HEAD": "h", "n/y": "mine"}, want: "?n"},
		"nested, dir goes":  {from: with(layout{"d/b": "b"}), to: with(layout{"d": "new"}), disk: layout{"d/s/.git": "h"}, want: "?d/s"},
		"submodule dir":     {from: with(layout{"s": "sub"}), to: with(layout{"s": "new"}), disk: layout{"s/f": "mine"}, want: "?s/f"},
		"in a submodule":    {from: with(layout{"s": "sub"}), to: with(layout{"s/f": "new"}), disk: layout{"s/f": "mine"}, want: "?s/f"},
		// The abort of a merge that had removed a file.
		"restored by abort": {from: a, to: with(layout{"ign": "old"}), disk: layout{"ign": "mine"}, want: "?ign"},
		"edited":            {from: a, to: with(layout{"a": "two"}), disk: layout{"a": "mine"}, want: "Ma"},
		"edited, removed":   {from: a, to: layout{".gitignore": "ign*\n"}, disk: layout{"a": "mine"}, want: "Ma"},
		"deleted":           {from: a, to: with(layout{"a": "two"}), disk: layout{"a": ""}, want: "Ma"},
		"staged":            {from: a, to: with(layout{"a": "two"}), disk: layout{"a": "mine"}, staged: []string{"a"}, want: "Ma"},
		"abort":             {from: a, to: with(layout{"a": "two"}), disk: layout{"a": "mine"}, discard: []string{"a"}},
		"abort, ignored": {from: a, to: with(layout{"ign": "old"}), disk: layout{"ign": "mine"},
			discard: []string{"a", "ign"}, want: "?ign"},

		// Staged files that are no longer on disk.
		"staged below a file": {from: a, to: with(layout{"d": "new"}), disk: layout{"d/u": "mine"}, staged: []string{"d/u"}, want: "Md/u"},
		"staged above a file": {from: a, to: with(layout{"d/x": "new"}), disk: layout{"d": "mine"}, staged: []string{"d"}, want: "Md"},

		"abort, staged below": {from: a, to: with(layout{"d": "new"}), disk: layout{"d/u": "mine"},
			staged: []string{"d/u"}, discard: []string{"d/u"}, want: "Md/u"},
		"abort, staged above": {from: a, to: with(layout{"d/x": "new"}), disk: layout{"d": "mine"},
			staged: []string{"d"}, discard: []string{"d"}},

		// Out of the index, so Git no longer tracks what is on disk.
		"unstaged file":        {from: a, to: with(layout{"a": "two"}), disk: layout{"a": "mine"}, removed: []string{"a"}, want: "?a"},
		"abort, unstaged file": {from: a, to: with(layout{"a": "two"}), disk: layout{"a": "mine"}, removed: []string{"a"}, discard: []string{"a"}, want: "?a"},
		"abort, unstaged file goes": {from: a, to: layout{".gitignore": "ign*\n"}, disk: layout{"a": "mine"},
			removed: []string{"a"}, discard: []string{"a"}, want: "?a"},
		"removal":        {from: a, to: with(layout{"a": "two"}), disk: layout{"a": ""}, removed: []string{"a"}, want: "Ma"},
		"abort, removal": {from: a, to: with(layout{"a": "two"}), disk: layout{"a": ""}, removed: []string{"a"}, discard: []string{"a"}},

		// Another repository in the place of a tracked path. Discard names only the path.
		"abort, file is a repository": {from: a, to: with(layout{"a": "two"}), disk: layout{"a": "", "a/.git/HEAD": "h"},
			discard: []string{"a"}, want: "?a"},

		// The trees agree on the path of the conflict.
		"conflict, now a dir with ignored": {from: a, to: a, disk: layout{"a": "", "a/ign": "mine"},
			conflict: []string{"a"}, discard: []string{"a"}, want: "?a/ign"},
		"conflict, now a dir with untracked": {from: a, to: a, disk: layout{"a": "", "a/u": "mine"},
			conflict: []string{"a"}, discard: []string{"a"}, want: "?a/u"},
		"conflict below ignored": {from: with(layout{"ign/x": "x"}), to: with(layout{"ign/x": "x"}), disk: layout{"ign": "mine"},
			conflict: []string{"ign/x"}, discard: []string{"ign/x"}, want: "?ign"},
		"conflict below a link": {from: with(layout{"ign/x": "x"}), to: with(layout{"ign/x": "x"}), disk: layout{"ign": "->" + outside},
			conflict: []string{"ign/x"}, discard: []string{"ign/x"}, want: "?ign"},

		"clean":            {from: with(layout{"d/b": "b", "l": "->a"}), to: with(layout{"d": "new", "l/x": "new"})},
		"empty dirs":       {from: a, to: with(layout{"d": "new"}), disk: layout{"d/e/f/": ""}},
		"submodule goes":   {from: with(layout{"s": "sub"}), to: a, disk: layout{"s/f": "mine"}},
		"submodule moves":  {from: a, to: with(layout{"s": "sub"}), disk: layout{"s/f": "mine"}},
		"beside the move":  {from: with(layout{"k": "k"}), to: with(layout{"k": "k", "d/x": "new"}), disk: layout{"k": "mine", "ign": "mine", "d/u": "mine"}},
		"beside the abort": {from: with(layout{"k": "k"}), to: with(layout{"k": "k", "a": "two"}), disk: layout{"k": "mine", "ign": "mine"}, discard: []string{"a"}},
	}
	// Names that differ only in case are one file on some disks.
	for name, test := range map[string]protectCase{
		"case, untracked": {from: a, to: with(layout{"ign": "new"}), disk: layout{"Ign": "mine"}, want: "?Ign"},
		"case, directory": {from: a, to: with(layout{"ign/x": "new"}), disk: layout{"Ign/x": "mine"}, want: "?Ign/x"},
		"case, tracked":   {from: a, to: with(layout{"A": "new"}), want: "Ma"},
	} {
		if !foldsCase(t) {
			test.want = ""
		}
		cases[name] = test
	}

	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			m, from := newMover(t, test.from)
			for _, path := range test.conflict {
				m.unmerge(from, path)
			}
			m.write(test.disk)
			for _, path := range test.staged {
				m.plain("", []string{"GIT_DIR=" + m.repo.GitDir, "GIT_WORK_TREE=" + m.repo.WorkTree}, "-C", m.repo.WorkTree, "add", path)
				m.write(layout{path: test.from[path]})
			}
			for _, path := range test.removed {
				m.plain("0 "+strings.Repeat("0", 40)+"\t"+path+"\n", []string{"GIT_INDEX_FILE=" + filepath.Join(m.repo.GitDir, "index")}, "update-index", "--index-info")
			}
			before, index := read(t, m.repo.WorkTree), m.index()
			err := Apply(t.Context(), m.git, Move{m.repo, from, m.tree(test.to), test.discard, nil})
			after := read(t, m.repo.WorkTree)
			var got []string
			if blocked := (*InTheWayError)(nil); errors.As(err, &blocked) {
				for _, o := range blocked.Files {
					got = append(got, map[bool]string{true: "M", false: "?"}[o.Tracked]+o.Path)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, ",") != test.want {
				t.Fatalf("obstacles %q, want %q", got, test.want)
			}
			switch {
			case test.want != "":
				if !maps.Equal(before, after) || m.index() != index {
					t.Errorf("a refused move changed the workspace:\n%q\n%q", before, after)
				}
			default:
				for path, data := range test.to {
					local := test.from[path] == data && test.disk[path] != ""
					if !local && data != "sub" && after[path] != data {
						t.Errorf("%q is %q, want %q", path, after[path], data)
					}
				}
				// What neither tree has stays as it was.
				for path, data := range test.disk {
					if test.from[path] == test.to[path] && !slices.Contains(test.discard, path) && !strings.HasSuffix(path, "/") && after[path] != data {
						t.Errorf("%q is %q, want %q", path, after[path], data)
					}
				}
			}
			if left := read(t, outside); len(left) != 0 {
				t.Errorf("written outside the workspace: %q", left)
			}
		})
	}
}

func TestApplyAfterConflict(t *testing.T) {
	a := layout{"a": "one\n", "b": "b\n"}
	for name, discard := range map[string][]string{"kept": nil, "dropped": {"a"}} {
		t.Run(name, func(t *testing.T) {
			m, from := newMover(t, a)
			m.unmerge(from, "a")
			m.write(layout{"a": "edited"})
			// The trees agree on a, but the conflict is in the index.
			err := Apply(t.Context(), m.git, Move{m.repo, from, m.tree(layout{"a": "one\n", "b": "two\n"}), discard, nil})
			got := read(t, m.repo.WorkTree)
			var blocked *InTheWayError
			switch {
			case discard == nil && (!errors.As(err, &blocked) || got["a"] != "edited" || got["b"] != "b\n"):
				t.Errorf("%v, %q", err, got)
			case discard != nil && (err != nil || got["a"] != "one\n" || got["b"] != "two\n"):
				t.Errorf("%v, %q", err, got)
			}
		})
	}
}

// A restored conflict path and a staged file cannot be one a directory of the
// other. Without a refusal, Git drops one of them without a message.
func TestApplyConflictBesideStaged(t *testing.T) {
	for _, test := range []struct{ conflict, staged, want string }{
		{"d", "d/u", "d/u"}, // Also in Discard: Git would keep it and not restore d.
		{"d/x", "d", "d"},
	} {
		m, from := newMover(t, layout{test.conflict: "c\n"})
		m.unmerge(from, test.conflict)
		id := m.plain("", nil, "rev-parse", from+":"+test.conflict)
		m.plain("100644 "+id+" 0\t"+test.staged+"\n", []string{"GIT_INDEX_FILE=" + filepath.Join(m.repo.GitDir, "index")}, "update-index", "--index-info")
		m.write(layout{test.conflict: ""})
		discard := []string{test.conflict}
		if test.conflict == "d" {
			discard = append(discard, test.staged)
		}
		err := Apply(t.Context(), m.git, Move{m.repo, from, from, discard, nil})
		if blocked := (*InTheWayError)(nil); !errors.As(err, &blocked) || !slices.Equal(blocked.Files, []Obstacle{{test.want, true}}) {
			t.Errorf("%v: %v", test, err)
		}
	}
}

// A listing can be longer than the default output limit of the runner.
func TestApplyLargeTree(t *testing.T) {
	a := layout{"a": "one\n"}
	m, from := newMover(t, a)
	id := m.plain("", nil, "rev-parse", from+":a")
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index")}
	var lines strings.Builder
	for i := range 80_000 {
		fmt.Fprintf(&lines, "100644 %s\tnew/%0200d\n", id, i)
	}
	m.plain(lines.String()+"100644 "+id+"\tu\n", env, "update-index", "--index-info")
	m.write(layout{"u": "mine"})
	// The move is refused, so the files are never written.
	err := Apply(t.Context(), m.git, Move{Repo: m.repo, From: from, To: m.plain("", env, "write-tree")})
	if blocked := (*InTheWayError)(nil); !errors.As(err, &blocked) || blocked.Files[0].Path != "u" {
		t.Error(err)
	}
}

// A new time alone is no edit. Settings of the clone cannot turn the check off.
func TestApplyCloneState(t *testing.T) {
	a := layout{"a": "one\n"}
	m, from := newMover(t, a)
	to := m.tree(layout{"a": "two\n", "u": "new"})
	m.write(layout{"u": "mine"})
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(m.repo.WorkTree, "a"), old, old); err != nil {
		t.Fatal(err)
	}
	move := Move{Repo: m.repo, From: from, To: to}
	for _, setting := range [][]string{{"core.excludesFile", "x"}, {"core.ignorecase", "true"}} {
		m.plain("", nil, "config", setting[0], setting[1])
		err := Apply(t.Context(), m.git, move)
		var blocked *InTheWayError
		if !errors.As(err, &blocked) && !errors.Is(err, gitcmd.ErrUnsafe) {
			t.Errorf("%v: %v", setting, err)
		}
		m.plain("", nil, "config", "--unset", setting[0])
	}
	if got := read(t, m.repo.WorkTree); got["a"] != "one\n" || got["u"] != "mine" {
		t.Fatalf("changed: %q", got)
	}
	if err := Apply(t.Context(), m.git, Move{Repo: m.repo, From: "HEAD", To: to}); err == nil {
		t.Error("a name instead of an ID was accepted")
	}
	if err := os.Remove(filepath.Join(m.repo.WorkTree, "u")); err != nil {
		t.Fatal(err)
	}
	if err := Apply(t.Context(), m.git, move); err != nil {
		t.Error(err)
	}
}
