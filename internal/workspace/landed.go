package workspace

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// Landing says whether the target branch has the work up to a commit. Only
// Landed reports proof. "Not NotLanded" is no proof.
type Landing int

const (
	Unknown   Landing = iota // No proof either way. It comes with an error.
	NotLanded                // The proof failed.
	// The workspace made no commit of its own. The commit is in the target
	// branch, so there is no work that could have landed.
	NoOwnCommits
	Ancestor   // The commit is in the history of the target tip.
	SameResult // The target tip has the same result for every path that the work changed.
)

// Landed is true only for work that is proven to be in the target branch.
func (l Landing) Landed() bool { return l == Ancestor || l == SameResult }

func (l Landing) String() string {
	return [...]string{"unknown", "not landed", "no own commits", "ancestor", "same result"}[l]
}

// Commits are full IDs of commits that the clone already has.
type Commits struct {
	Head string // The work: the commit of the workspace or of its remote branch.
	// The commit of the target branch where the workspace started, or where it
	// was last fast-forwarded to.
	Start  string
	Target string // The tip of the target branch from a fetch that succeeded.
}

// ProveLanded compares commits of the bare clone in dir. It does not fetch. It
// reads no ref, so a tag or a branch proves nothing. The error is nil exactly
// when the answer is not Unknown.
func ProveLanded(ctx context.Context, run *gitcmd.Runner, dir string, c Commits) (Landing, error) {
	git := func(stdin string, args ...string) (string, error) {
		out, err := run.Run(ctx, gitcmd.Command{Repo: gitcmd.Repo{Dir: dir}, Args: args, Stdin: []byte(stdin)})
		return string(out), err
	}
	ids := []string{c.Head, c.Start, c.Target}
	// Each answer must start with the ID as given. So a name, a short ID and a
	// tag, which Git would follow to its commit, do not pass.
	out, err := git(strings.Join(ids, "\n")+"\n", "cat-file", "--batch-check")
	if err != nil {
		return Unknown, err
	}
	lines := strings.Split(out, "\n")
	for i, id := range ids {
		if i >= len(lines) || !strings.HasPrefix(lines[i], id+" commit ") {
			return Unknown, errors.New("landing proof: a commit is missing or is not a commit")
		}
	}

	ancestor := func(old, tip string) (bool, error) { return IsAncestor(ctx, run, dir, old, tip) }
	landed, err := ancestor(c.Head, c.Target)
	if err != nil {
		return Unknown, err
	}
	if landed {
		none, err := ancestor(c.Head, c.Start)
		switch {
		case err != nil:
			return Unknown, err
		case none:
			return NoOwnCommits, nil
		}
		return Ancestor, nil
	}

	// This fails for unrelated histories, which have no merge base.
	out, err = git("", "merge-base", "--all", c.Head, c.Target)
	if err != nil {
		return Unknown, fmt.Errorf("landing proof: merge base: %w", err)
	}
	base := strings.TrimSuffix(out, "\n")
	if strings.Contains(base, "\n") {
		return Unknown, errors.New("landing proof: the history has several merge bases")
	}

	// diff maps each path that differs to A, D, M or T. A rename stays a
	// deletion and an addition, and a change of a submodule always counts.
	diff := func(from, to string) (map[string]string, error) {
		out, err := git("", "diff", "-z", "--name-status", "--no-renames",
			"--ignore-submodules=none", from, to)
		fields := strings.Split(out, "\x00")
		paths := map[string]string{}
		for i := 0; i+1 < len(fields); i += 2 {
			paths[fields[i+1]] = fields[i]
		}
		return paths, err
	}
	changed, err := diff(base, c.Head)
	if err != nil {
		return Unknown, err
	}
	if len(changed) == 0 {
		return NotLanded, nil // Earlier commits can hold work that a later one took back.
	}
	differs, err := diff(c.Head, c.Target)
	if err != nil {
		return Unknown, err
	}
	// Also a commit before the last one can hold work: a path that it changed and a
	// later one put back. The target can lack it, and nothing else says so. For a
	// merge, these are only the paths that differ from every parent.
	out, err = git("", "log", "-z", "--format=", "-c", "--name-only", "--no-renames",
		"--ignore-submodules=none", c.Head, "^"+c.Target)
	if err != nil {
		return Unknown, err
	}
	for path := range strings.SplitSeq(out, "\x00") {
		if _, ok := changed[path]; path != "" && !ok {
			return NotLanded, nil
		}
	}
	// The directories that the work added files to.
	filled := map[string]bool{}
	for path, status := range changed {
		for dir := range parents(path) {
			filled[dir] = filled[dir] || status == "A"
		}
	}
	for path := range differs {
		if _, ok := changed[path]; ok {
			return NotLanded, nil
		}
		// The work deleted a file, and the target has a directory in its place.
		// The files in it have other paths than the deleted one.
		for dir := range parents(path) {
			if changed[dir] == "D" && !filled[dir] {
				return NotLanded, nil
			}
		}
	}
	return SameResult, nil
}

// IsAncestor reports whether the history of tip has old, in the clone in dir.
func IsAncestor(ctx context.Context, run *gitcmd.Runner, dir, old, tip string) (bool, error) {
	_, err := run.Run(ctx, gitcmd.Command{Repo: gitcmd.Repo{Dir: dir}, Args: []string{"merge-base", "--is-ancestor", old, tip}})
	// Not errors.As: a refusal of the clone can wrap an exit status 1.
	if exit, ok := err.(*gitcmd.ExitError); ok && exit.Code == 1 {
		return false, nil
	}
	return err == nil, err
}

// parents yields every directory above a path of a tree.
func parents(path string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for i, b := range []byte(path) {
			if b == '/' && !yield(path[:i]) {
				return
			}
		}
	}
}
