package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// ErrStale says that a file is not what an earlier look saw.
var ErrStale = errors.New("the workspace changed after the snapshot")

// MaxFile is the limit of ReadFile in bytes.
const MaxFile = 100 << 20

// resolutionRefs is above the saved edits of a workspace. Each is a tree, with
// its own ID as the last part of the ref, so that a repeat adds no second one.
func resolutionRefs(handle string) string { return "refs/pr-guard/resolution/" + handle }

func changedInput(name string) Refusal {
	return Refusal(fmt.Sprintf("the target branch has moved and changes the merge of a file that you have edited: %.200q. "+
		"Save your edits, call resolve with abort, then refresh again", name))
}

// classifyInputs splits edited into files whose three merge inputs match in m
// and next (carried) and files whose inputs changed (returned). Unedited paths
// from m.Returned stay in returned; edited ones whose inputs still match go to
// keepReturned so clean-merged entries remain tracked in next.Conflicts. A
// "path~commit" still present in next.Conflicts stays there and is in neither
// carried nor returned. It refuses several merge bases, a changed path that is
// a directory in next.Tree, or an unmapped "path~commit".
func (p *Publication) classifyInputs(ctx context.Context, git *gitcmd.Runner, m, next Merging, edited []string) (carried, returned, keepReturned []string, err error) {
	repo, err := p.View.Worktree()
	if err != nil {
		return nil, nil, nil, err
	}
	// A renamed file has other paths in the commits. Its stages show its inputs,
	// and without stages the result does.
	f, err := readMove(ctx, git, repo, next)
	if err != nil {
		return nil, nil, nil, err
	}
	f.addPlain(next)
	dirs := map[string]bool{}
	for entry := range f.tree {
		for i := range len(entry) {
			if entry[i] == '/' {
				dirs[entry[:i]] = true
			}
		}
	}
	for _, name := range m.Returned {
		if slices.Contains(edited, name) {
			continue
		}
		if dirs[name] {
			return nil, nil, nil, changedInput(name)
		}
		returned = append(returned, name)
	}
	if len(edited) == 0 {
		return nil, returned, nil, nil
	}
	run := listingRun(ctx, git, p.View.Clone)
	var bases [2]string
	for i, target := range []string{m.Base, next.Base} {
		out, err := run("merge-base", "--all", m.Head, target)
		if err != nil {
			return nil, nil, nil, err
		}
		if bases[i] = strings.TrimSpace(out); strings.Contains(bases[i], "\n") {
			return nil, nil, nil, Refusal("the target branch has moved and has several merge bases with the workspace: " +
				"save your edits, call resolve with abort, then refresh again")
		}
	}
	before, after := m.stagesOf(), next.stagesOf()
	changed := map[string]bool{}
	for _, pair := range [][2]string{bases, {m.Base, next.Base}, {m.Tree, next.Tree}} {
		diff, err := readMove(ctx, git, repo, Merging{Head: pair[0], Tree: pair[1]})
		if err != nil {
			return nil, nil, nil, err
		}
		for _, name := range diff.paths {
			// The markers in the result of a conflict name the target commit.
			if pair[0] != m.Tree || before[name] == "" {
				changed[name] = true
			}
		}
	}
	for _, name := range edited {
		// A name "path~commit" has the target commit in it.
		if plain := plainName(name, m.Head, m.Base); plain != name {
			if slices.ContainsFunc(next.Conflicts, func(c string) bool { return plainName(c, m.Head, next.Base) == plain }) {
				continue
			}
			return nil, nil, nil, changedInput(name)
		}
		wasReturned := slices.Contains(m.Returned, name)
		wasMergeConflict := slices.Contains(m.Conflicts, name) && !wasReturned
		inNext := slices.Contains(f.paths, name) || wasReturned
		if !inNext || before[name] != after[name] ||
			wasMergeConflict != slices.Contains(next.Conflicts, name) || changed[name] {
			if dirs[name] {
				return nil, nil, nil, changedInput(name)
			}
			returned = append(returned, name)
			continue
		}
		carried = append(carried, name)
		if wasReturned && !slices.Contains(next.Conflicts, name) {
			keepReturned = append(keepReturned, name)
		}
	}
	return carried, returned, keepReturned, nil
}

// stagesOf maps each path to its records in Stages.
func (m Merging) stagesOf() map[string]string {
	stages := map[string]string{}
	for record := range strings.SplitSeq(m.Stages, "\x00") {
		_, name, _ := strings.Cut(record, "\t")
		stages[name] += record + "\n"
	}
	return stages
}

// saveTree writes the tree of m with the edited files as they are on disk,
// without updating a ref. The caller records the ref once the move is accepted,
// and compares the files with it again so an edit during the read is found.
func (p *Publication) saveTree(ctx context.Context, git *gitcmd.Runner, m Merging, edited []string) (string, error) {
	repo, err := p.View.Worktree()
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(repo.WorkTree)
	if err != nil {
		return "", err
	}
	defer root.Close()
	files := map[string]entry{}
	for _, name := range edited {
		info, err := OnDisk(root, name)
		if err == nil && (info == nil || info.IsDir()) { // What is in a directory is looked at on its own.
			continue
		}
		mode, content, err := ReadFile(root, name)
		if errors.Is(err, ErrStale) {
			err = errMoveEdited
		}
		if err != nil {
			return "", err
		}
		id, err := git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Stdin: content,
			Args: []string{"hash-object", "-w", "--no-filters", "--stdin"}})
		if err != nil {
			return "", err
		}
		files[name] = entry{mode, strings.TrimSpace(string(id))}
	}
	return p.treeOf(ctx, git, repo, m.Tree, Merging{Stages: entries(edited, files)})
}

// ReadFile returns the Git mode and the content of a file, or the target of a link.
func ReadFile(root *os.Root, name string) (string, []byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", nil, ErrStale
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := root.Readlink(name)
		if err != nil {
			return "", nil, ErrStale
		}
		return "120000", []byte(target), nil
	}
	// Without O_NONBLOCK, a pipe that replaced the file would block.
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", nil, ErrStale
	}
	defer file.Close()
	if now, err := file.Stat(); err != nil || !now.Mode().IsRegular() {
		return "", nil, ErrStale
	}
	content, err := io.ReadAll(io.LimitReader(file, MaxFile+1))
	if err != nil {
		return "", nil, ErrStale
	}
	if len(content) > MaxFile {
		return "", nil, Refusal(fmt.Sprintf("the file is too large: %.200q", name))
	}
	if info.Mode()&0o100 != 0 {
		return "100755", content, nil
	}
	return "100644", content, nil
}

// dropResolutions deletes the refs of all saved edits of a workspace.
func dropResolutions(ctx context.Context, git *gitcmd.Runner, clone gitcmd.Repo, handle string) error {
	out, err := git.Run(ctx, gitcmd.Command{Repo: clone,
		Args: []string{"for-each-ref", "--format=delete %(refname)", resolutionRefs(handle)}})
	if err == nil {
		_, err = git.Run(ctx, gitcmd.Command{Repo: clone, Stdin: out, Args: []string{"update-ref", "--stdin"}})
	}
	return err
}
