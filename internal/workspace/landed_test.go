//go:build unix

package workspace

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/sandbox"
)

// files is a whole tree: path to content. The prefix "x:" makes a file
// executable, "l:" a symlink and "m:" a submodule.
type files map[string]string

// landedRepo is a bare clone. Commits are made without a work tree, so odd and
// similar names work on every disk.
type landedRepo struct {
	t   *testing.T
	dir string
	run *gitcmd.Runner
	n   int
}

func newLandedRepo(t *testing.T) *landedRepo {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	run, err := gitcmd.New(path)
	if err != nil {
		t.Fatal(err)
	}
	r := &landedRepo{t: t, dir: t.TempDir(), run: run}
	r.git("", "init", "--quiet", "--bare", "--template=")
	return r
}

func (r *landedRepo) git(stdin string, args ...string) string {
	r.t.Helper()
	cmd := sandbox.Git(r.t.Context(), r.dir, args...)
	cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+filepath.Join(r.dir, "test-index"),
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func (r *landedRepo) commit(tree files, parents ...string) string {
	r.t.Helper()
	var index strings.Builder
	for path, content := range tree {
		mode, id := "100644", ""
		switch kind, rest, _ := strings.Cut(content, ":"); kind {
		case "x":
			mode, content = "100755", rest
		case "l":
			mode, content = "120000", rest
		case "m":
			mode, id = "160000", strings.Repeat(rest, 40)
		}
		if id == "" {
			id = r.git(content, "hash-object", "-w", "--stdin")
		}
		fmt.Fprintf(&index, "%s %s\t%s\x00", mode, id, path)
	}
	os.Remove(filepath.Join(r.dir, "test-index"))
	r.git(index.String(), "update-index", "-z", "--index-info")
	r.n++ // Two commits with the same tree and parents stay different.
	args := []string{"commit-tree", "-m", fmt.Sprint(r.n), r.git("", "write-tree")}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return r.git("", args...)
}

func (r *landedRepo) check(want Landing, head, start, target string) {
	r.t.Helper()
	got, err := ProveLanded(r.t.Context(), r.run, r.dir, Commits{head, start, target})
	if got != want || (err == nil) == (want == Unknown) {
		r.t.Errorf("got %v, %v, want %v", got, err, want)
	}
	if got.Landed() != (want == Ancestor || want == SameResult) {
		r.t.Errorf("%v.Landed() = %v", got, got.Landed())
	}
}

// The work and the target both start at base. The target gets one commit per
// tree, none of them with the commits of the work.
func TestLandedByContent(t *testing.T) {
	base := files{"a": "1", "b": "1", "keep": "1"}
	work := files{"a": "2", "b": "2", "keep": "1"}
	odd := files{"a b": "1", "-n": "1", "q\"'\\": "1", "line\nbreak": "1", "tab\t": "1", "*": "1", ":(top)x": "1",
		"caf\u00e9": "1", "cafe\u0301": "1", "Case": "1", "case": "2", "b\xff": "1"}
	hidden := "[submodule \"s\"]\n\tpath = s\n\turl = ./s\n\tignore = all\n"
	for _, test := range []struct {
		name       string
		base, head files
		target     []files
		want       Landing
	}{
		{"squash", base, work, []files{work}, SameResult},
		{"batch landing", base, work, []files{{"a": "2", "b": "2", "keep": "9", "other": "1"}}, SameResult},
		{"nothing landed", base, work, []files{{"a": "1", "b": "1", "keep": "9"}}, NotLanded},
		{"partly landed", base, work, []files{{"a": "2", "b": "1", "keep": "1"}}, NotLanded},
		{"similar content", base, work, []files{{"a": "2", "b": "2\n", "keep": "1"}}, NotLanded},
		{"later edit", base, work, []files{work, {"a": "3", "b": "2", "keep": "1"}}, NotLanded},
		{"reverted", base, work, []files{work, base}, NotLanded},
		{"revert reverted", base, work, []files{work, base, work}, SameResult},
		{"reverted before", base, work, []files{base, work, base}, NotLanded},
		{"empty commit", base, base, []files{work}, NotLanded},

		{"rename", files{"old": "1"}, files{"new": "1"}, []files{{"new": "1"}}, SameResult},
		{"rename, old path kept", files{"old": "1"}, files{"new": "1"}, []files{{"old": "1", "new": "1"}}, NotLanded},
		{"rename, edit at the old path", files{"old": "1"}, files{"new": "1"}, []files{{"old": "2", "new": "1"}}, NotLanded},
		// With rename detection, Git would name the new path only once.
		{"rename, new path missing", files{"old": "1", "k": "1"}, files{"new": "1", "k": "1"}, []files{{"k": "1"}}, NotLanded},
		{"deletion", base, files{"a": "1", "b": "1"}, []files{{"a": "9", "b": "1"}}, SameResult},
		{"deletion missing", base, files{"a": "1", "b": "1"}, []files{{"a": "9", "b": "1", "keep": "1"}}, NotLanded},

		{"mode", base, files{"a": "x:1", "b": "1", "keep": "1"}, []files{{"a": "x:1", "b": "1", "keep": "1"}}, SameResult},
		{"mode missing", base, files{"a": "x:1", "b": "1", "keep": "1"}, []files{{"a": "1", "b": "1", "keep": "9"}}, NotLanded},
		{"symlink", files{"a": "t"}, files{"a": "l:t"}, []files{{"a": "l:t"}}, SameResult},
		{"symlink as a file", files{"a": "1"}, files{"a": "l:t"}, []files{{"a": "t"}}, NotLanded},
		{"link target", files{"a": "l:s"}, files{"a": "l:t"}, []files{{"a": "l:u"}}, NotLanded},
		{"submodule", files{"s": "m:1"}, files{"s": "m:2"}, []files{{"s": "m:2"}}, SameResult},
		{"other submodule commit", files{"s": "m:1"}, files{"s": "m:2"}, []files{{"s": "m:3"}}, NotLanded},
		// .gitmodules asks Git to hide the change.
		{"ignored submodule", files{"s": "m:1"}, files{"s": "m:2", ".gitmodules": hidden},
			[]files{{"s": "m:1", ".gitmodules": hidden}}, NotLanded},

		{"file to directory", files{"d": "1"}, files{"d/f": "1"}, []files{{"d/f": "1", "d/g": "1"}}, SameResult},
		{"file to directory missing", files{"d": "1"}, files{"d/f": "1"}, []files{{"d": "1"}}, NotLanded},
		{"directory to file", files{"d/f": "1"}, files{"d": "1"}, []files{{"d": "1"}}, SameResult},
		{"directory still there", files{"d/f": "1"}, files{"d": "1"}, []files{{"d/g": "1"}}, NotLanded},
		{"deleted file is a directory", files{"d": "1", "k": "1"}, files{"k": "1"}, []files{{"d/e/f": "1", "k": "1"}}, NotLanded},
		{"deleted directory", files{"d/f": "1", "k": "1"}, files{"k": "1"}, []files{{"d/g": "1", "k": "1"}}, SameResult},

		{"odd names", files{}, odd, []files{odd}, SameResult},
		{"odd name missing", files{}, files{"line\nbreak": "1", "x": "1"}, []files{{"line": "1", "x": "1"}}, NotLanded},
		{"other case", files{}, files{"Case": "1"}, []files{{"case": "1"}}, NotLanded},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newLandedRepo(t)
			start := r.commit(test.base)
			head := r.commit(test.head, start)
			target := start
			for _, tree := range test.target {
				target = r.commit(tree, target)
			}
			r.check(test.want, head, start, target)
		})
	}
}

func TestLandedByHistory(t *testing.T) {
	r := newLandedRepo(t)
	base := files{"a": "1", "t": "1"}
	start := r.commit(base)
	one := r.commit(files{"a": "2", "t": "1"}, start)
	two := r.commit(files{"a": "2", "b": "1", "t": "1"}, one)
	moved := r.commit(files{"a": "1", "t": "2"}, start)

	r.check(NoOwnCommits, start, start, start)
	r.check(NoOwnCommits, start, start, moved)
	r.check(NoOwnCommits, start, moved, moved) // Behind its start.
	r.check(Ancestor, two, start, two)         // Fast-forward.
	merged := r.commit(files{"a": "2", "b": "1", "t": "2"}, moved, two)
	r.check(Ancestor, two, start, merged)
	r.check(Ancestor, two, start, r.commit(base, merged)) // Reverted, still in the history.

	// The target has all that is left of the work, but not what it took back.
	odd := r.commit(files{"a": "1", "t": "1", "line\nbreak": "1"}, start)
	r.check(NotLanded, r.commit(files{"a": "2", "t": "1"}, odd), start, r.commit(files{"a": "2", "t": "1"}, start))
	extra := r.commit(files{"a": "2", "t": "2", "x": "1"}, one, moved) // Only the merge adds x.
	r.check(NotLanded, r.commit(files{"a": "2", "t": "2"}, extra), start, r.commit(files{"a": "2", "t": "2"}, moved))
	// An earlier version of a path that landed is no work of its own.
	r.check(SameResult, r.commit(files{"a": "3", "t": "1"}, one), start, r.commit(files{"a": "3", "t": "1"}, start))

	rebased := r.commit(files{"a": "2", "t": "2"}, moved)
	rebased = r.commit(files{"a": "2", "b": "1", "t": "2"}, rebased)
	r.check(SameResult, two, start, rebased)

	// The target was merged into the work. Only the work's own paths count.
	refreshed := r.commit(files{"a": "2", "b": "1", "t": "2"}, two, moved)
	r.check(NotLanded, refreshed, start, moved)
	squashed := r.commit(files{"a": "2", "b": "1", "t": "2"}, moved)
	r.check(SameResult, refreshed, start, r.commit(files{"a": "2", "b": "1", "t": "3"}, squashed))
	// Merged after the squash, the work has no changed path left.
	r.check(NotLanded, r.commit(files{"a": "2", "b": "1", "t": "2"}, two, squashed), start, squashed)

	// The target lost the commit where the workspace started.
	r.check(NotLanded, moved, moved, r.commit(files{"a": "3", "t": "1"}, start))

	left := r.commit(files{"a": "2", "t": "2"}, one, moved)
	right := r.commit(files{"a": "2", "t": "2"}, moved, one)
	r.check(Unknown, left, start, right)         // Two merge bases.
	r.check(Unknown, two, start, r.commit(base)) // Unrelated histories.
}

func TestRefsAreNoEvidence(t *testing.T) {
	r := newLandedRepo(t)
	start := r.commit(files{"a": "1"})
	head := r.commit(files{"a": "2"}, start)
	target := r.commit(files{"a": "3"}, start)
	twin := r.commit(files{"a": "2"}, start) // The same tree as the work.
	r.git("", "update-ref", "refs/heads/main", target)
	r.git("", "update-ref", "refs/tags/main", twin)
	r.git("", "update-ref", "refs/remotes/origin/main", head)
	r.git("", "replace", target, r.commit(files{"a": "3"}, head))
	r.git("", "merge-base", "--is-ancestor", head, target) // Plain Git is fooled.
	r.check(NotLanded, head, start, target)
}

func TestUnknown(t *testing.T) {
	r := newLandedRepo(t)
	start := r.commit(files{"a": "1"})
	mid := r.commit(files{"a": "2"}, start)
	head := r.commit(files{"a": "3"}, mid)
	target := r.commit(files{"a": "3"}, start)
	r.check(SameResult, head, start, target)

	r.git("", "tag", "-a", "-m", "t", "v1", target)
	for _, bad := range []string{
		"", // A fetch that failed has no tip.
		"v1", target[:12], head + "^", strings.Repeat("1", 40),
		r.git("", "rev-parse", "v1"), r.git("", "rev-parse", target+"^{tree}"),
	} {
		r.check(Unknown, bad, start, target)
		r.check(Unknown, head, bad, target)
		r.check(Unknown, head, start, bad)
	}

	remove := func(id string) {
		t.Helper()
		if err := os.Remove(filepath.Join(r.dir, "objects", id[:2], id[2:])); err != nil {
			t.Fatal(err)
		}
	}
	// The history of the start is broken, so "no own commits" has no answer.
	lost := r.commit(files{"b": "1"})
	broken := r.commit(files{"b": "2"}, lost)
	next := r.commit(files{"a": "3", "c": "1"}, head)
	remove(lost)
	r.check(Unknown, head, broken, next)

	other := r.commit(files{"a": "4"}, start)
	remove(r.git("", "rev-parse", head+"^{tree}"))
	r.check(Unknown, head, start, other)
	remove(mid) // A parent of head.
	r.check(Unknown, head, start, target)

	if err := os.WriteFile(filepath.Join(r.dir, "shallow"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	r.check(Unknown, start, start, start)
}
