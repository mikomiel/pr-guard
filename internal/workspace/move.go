package workspace

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// Why a held merge cannot go to a new tip of the target branch.
const (
	errMoveEdited = Refusal("files of the held merge have changed during the refresh, or the index has other content of them: " +
		"run git add for them and refresh again, or save your edits and call resolve with abort")
	errMoveClean = Refusal("the target branch has moved and has no conflict now: save your edits, call resolve with abort, then refresh again")
)

// MoveHeld makes the held merge again with target. HEAD stays. Edits stay in
// files whose merge inputs did not change; a file whose input changed gets the
// new merge result and returns to Conflicts. All earlier edits are saved under
// a private resolution ref. The record has both merges until the end, so that
// Resume can finish an interrupted move. After an *InTheWayError, an
// OutsideError or a Refusal, the old merge is held as before.
func (p *Publication) MoveHeld(ctx context.Context, git *gitcmd.Runner, target string) error {
	paths, same, err := p.Held(ctx, git)
	if err != nil {
		return err
	}
	edited := slices.DeleteFunc(paths, func(name string) bool {
		_, ok := slices.BinarySearch(same, name)
		return ok
	})
	m := *p.turn.entry.Merge
	next := Merging{Head: m.Head, Base: target, Held: true}
	next.Tree, next.Conflicts, next.Stages, err = mergeTree(ctx, git, p.View.Clone, m.Head, target)
	if err == nil && (len(edited) > 0 || len(m.Returned) > 0) {
		var carried, returned, keepReturned []string
		if carried, returned, keepReturned, err = p.classifyInputs(ctx, git, m, next, edited); err == nil {
			for _, name := range slices.Concat(returned, keepReturned) {
				if !slices.Contains(next.Conflicts, name) {
					next.Conflicts = append(next.Conflicts, name)
					next.Returned = append(next.Returned, name)
				}
			}
			slices.Sort(next.Conflicts)
			slices.Sort(next.Returned)
			if len(next.Conflicts) == 0 {
				err = errMoveClean
			}
		}
		if err == nil && len(edited) > 0 {
			var saved string
			saved, err = p.saveTree(ctx, git, m, edited)
			if err == nil && len(carried) > 0 {
				var repo gitcmd.Repo
				var edits, pure *moveFiles
				var to string
				if repo, err = p.View.Worktree(); err == nil {
					edits, err = readMove(ctx, git, repo, Merging{Head: m.Tree, Tree: saved})
				}
				if err == nil {
					to, err = p.treeOf(ctx, git, repo, next.Tree, Merging{Stages: entries(carried, edits.tree)})
				}
				if err == nil {
					pure, err = readMove(ctx, git, repo, Merging{Head: next.Tree, Tree: to})
				}
				if err == nil {
					for _, name := range pure.paths {
						// A carried edit takes the place of a directory of the new merge, or the opposite.
						if _, ok := slices.BinarySearch(carried, name); !ok {
							err = changedInput(name)
							break
						}
					}
				}
				if err == nil && to != next.Tree {
					next.Carried = to
				}
			}
			if err == nil {
				if _, err = git.Run(ctx, gitcmd.Command{Repo: p.View.Clone,
					Args: []string{"update-ref", resolutionRefs(p.View.Handle) + "/" + saved, saved}}); err == nil {
					next.Saved = saved
				}
			}
		}
	} else if err == nil && len(next.Conflicts) == 0 {
		err = errMoveClean
	}
	if err != nil {
		return hideMerge(ctx, err)
	}
	callMergeStep(ctx, "move-saved")
	// The ref keeps the trees from gc, as directories of one tree. "old" has the
	// files as they are now, for a person who has to restore one.
	heldID, _ := hex.DecodeString(m.Tree)
	newID, _ := hex.DecodeString(next.Tree)
	oldID, _ := hex.DecodeString(cmp.Or(next.Saved, m.Tree))
	raw := fmt.Appendf(nil, "40000 held\x00%s40000 new\x00%s40000 old\x00%s", heldID, newID, oldID)
	if next.Carried != "" {
		toID, _ := hex.DecodeString(next.Carried)
		raw = fmt.Appendf(raw, "40000 to\x00%s", toID)
	}
	both, err := git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Args: []string{"hash-object", "-t", "tree", "-w", "--stdin"},
		Stdin: raw})
	if err == nil {
		_, err = git.Run(ctx, gitcmd.Command{Repo: p.View.Clone,
			Args: []string{"update-ref", p.mergeRef(), strings.TrimSpace(string(both))}})
	}
	if err != nil {
		return hideMerge(ctx, err)
	}
	p.turn.entry.Merge.Next = &next
	if err := p.turn.write(); err != nil {
		return err
	}
	callMergeStep(ctx, "move-recorded")
	return p.move(ctx, git, true)
}

// carry takes the files and the index from the held merge m to m.Next, from what
// the workspace shows. It writes nothing if a file that differs is neither as in
// m nor as in m.Next: that can be newer work. Edits that were saved stay in their
// files, which Git does not write. The caller stores the record.
func (p *Publication) carry(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging, first bool) error {
	next := *m.Next
	saved := cmp.Or(next.Saved, m.Tree)
	to := cmp.Or(next.Carried, next.Tree)
	edits, err := readMove(ctx, git, repo, Merging{Head: m.Tree, Tree: saved})
	if err != nil {
		return err
	}
	pure, err := readMove(ctx, git, repo, Merging{Head: next.Tree, Tree: to})
	if err != nil {
		return err
	}
	f, err := readMove(ctx, git, repo, Merging{Head: saved, Tree: to,
		Conflicts: slices.Concat(edits.paths, m.Conflicts, next.Conflicts)})
	if err != nil {
		return err
	}
	begun := false // A file is only as in the new merge.
	current := map[string]entry{}
	for _, name := range f.paths {
		now := f.head[name]
		known, err := f.disk(name, now)
		if err == nil && !known {
			now = f.tree[name]
			known, err = f.disk(name, now)
			begun = begun || known
		}
		if err != nil {
			return err
		}
		if !known && f.head[name] == (entry{}) && f.index[name] == (entry{}) {
			known, now = true, entry{} // Not tracked: Apply finds it in the way.
		}
		if !known || !f.unmerged[name] && f.index[name] != f.head[name] && f.index[name] != f.tree[name] &&
			f.index[name] != edits.head[name] {
			if first {
				return p.drop(ctx, git, errMoveEdited)
			}
			return EditedError(name)
		}
		current[name] = now
	}
	files := Merging{Stages: entries(f.paths, current)}
	from, err := p.treeOf(ctx, git, repo, saved, files)
	if err != nil {
		return err
	}
	// Without Discard, Apply refuses an edit that is made meanwhile.
	move := Move{Repo: repo, From: from, To: to, Keep: p.Lock()}
	err = p.rehearse(ctx, git, repo, files, move)
	if err == nil {
		err = p.stage(ctx, git, repo, files, "")
	}
	if err != nil && first { // Nothing has changed.
		return p.drop(ctx, git, err)
	}
	if err == nil {
		callMergeStep(ctx, "move-indexed")
		if err = Apply(ctx, git, move); errors.Is(err, gitcmd.ErrIndexLocked) {
			return errMerge // Git can have written files.
		}
	}
	// The index gets the entries of the hold, so an edit is one for each reader.
	m.Stages = entries(edits.paths, edits.head) + m.Stages
	if errors.As(err, new(*InTheWayError)) && !begun && p.stage(ctx, git, repo, m, "") == nil {
		return p.drop(ctx, git, err) // Only the stages were gone.
	}
	if err != nil {
		return err
	}
	callMergeStep(ctx, "move-applied")
	if p.stage(ctx, git, repo, Merging{Stages: entries(pure.paths, pure.head) + next.Stages}, "") != nil {
		return errMerge // Not an ErrIndexLocked: the files have changed.
	}
	callMergeStep(ctx, "move-staged")
	next.Saved, next.Carried = "", ""
	p.turn.entry.Merge = &next
	return nil
}

// entries is the input of "update-index --index-info" that gives names the
// entries of tree. The removals come first, so that none takes a new file with it.
func entries(names []string, tree map[string]entry) string {
	var drop, add strings.Builder
	for _, name := range names {
		fmt.Fprintf(&drop, "0 %040d\t%s\x00", 0, name)
		if now := tree[name]; now != (entry{}) {
			fmt.Fprintf(&add, "%s %s 0\t%s\x00", now.mode, now.id, name)
		}
	}
	return drop.String() + add.String()
}

// treeOf writes the tree that has the entries of files in place of those of base.
func (p *Publication) treeOf(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, base string, files Merging) (string, error) {
	temp, err := os.MkdirTemp("", "pr-guard-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	index := filepath.Join(temp, "index")
	if _, err = git.Run(ctx, gitcmd.Command{Repo: repo, Index: index, Args: []string{"read-tree", base}}); err == nil {
		err = p.stage(ctx, git, repo, files, index)
	}
	var out []byte
	if err == nil {
		out, err = git.Run(ctx, gitcmd.Command{Repo: repo, Index: index, Args: []string{"write-tree"}})
	}
	return strings.TrimSpace(string(out)), err
}
