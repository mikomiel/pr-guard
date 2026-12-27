package workspace

import (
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
	errMoveEdited = Refusal("the target branch has moved, and files of the held merge have changed: " +
		"save your edits, call resolve with abort, then refresh again")
	errMoveClean = Refusal("the target branch has moved and has no conflict now: call resolve with abort, then refresh again")
)

// MoveHeld makes the held merge again with target. HEAD stays. It refuses if a
// file is not as the hold has written it. The record has both merges until the
// end, so that Resume can finish an interrupted move. After an *InTheWayError, an
// OutsideError or a Refusal, the old merge is held as before.
func (p *Publication) MoveHeld(ctx context.Context, git *gitcmd.Runner, target string) error {
	paths, same, err := p.Held(ctx, git)
	if err != nil {
		return err
	}
	if len(same) < len(paths) {
		return errMoveEdited
	}
	m := *p.turn.entry.Merge
	next := Merging{Head: m.Head, Base: target, Held: true}
	next.Tree, next.Conflicts, next.Stages, err = mergeTree(ctx, git, p.View.Clone, m.Head, target)
	if err == nil && next.Conflicts == nil {
		err = errMoveClean
	}
	if err != nil {
		return hideMerge(ctx, err)
	}
	// The ref keeps both trees from gc, as directories of one tree.
	newID, _ := hex.DecodeString(next.Tree)
	oldID, _ := hex.DecodeString(m.Tree)
	both, err := git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Args: []string{"hash-object", "-t", "tree", "-w", "--stdin"},
		Stdin: fmt.Appendf(nil, "40000 new\x00%s40000 old\x00%s", newID, oldID)})
	if err == nil {
		_, err = git.Run(ctx, gitcmd.Command{Repo: p.View.Clone,
			Args: []string{"update-ref", p.mergeRef(), strings.TrimSpace(string(both))}})
	}
	if err != nil {
		return hideMerge(ctx, err)
	}
	p.turn.entry.Merge.Next = &next
	if err := p.turn.accept(); err != nil {
		return err
	}
	mergeStep("move-recorded")
	return p.move(ctx, git, true)
}

// carry takes the files and the index from the held merge m to m.Next, from what
// the workspace shows. It writes nothing if a file that differs is neither as in
// m nor as in m.Next: that can be newer work. The caller stores the record.
func (p *Publication) carry(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging, first bool) error {
	next := *m.Next
	f, err := readMove(ctx, git, repo, Merging{Head: m.Tree, Tree: next.Tree, Conflicts: slices.Concat(m.Conflicts, next.Conflicts)})
	if err != nil {
		return err
	}
	begun := false                // A file is only as in the new merge.
	var drop, add strings.Builder // The index entries of the files as they are now.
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
		if !known || !f.unmerged[name] && f.index[name] != f.head[name] && f.index[name] != f.tree[name] {
			if first {
				return p.drop(errMoveEdited)
			}
			return EditedError(name)
		}
		fmt.Fprintf(&drop, "0 %s\t%s\x00", strings.Repeat("0", len(m.Head)), name)
		if now != (entry{}) {
			fmt.Fprintf(&add, "%s %s 0\t%s\x00", now.mode, now.id, name)
		}
	}
	files := Merging{Stages: drop.String() + add.String()}
	from, err := p.treeOf(ctx, git, repo, m.Tree, files)
	if err != nil {
		return err
	}
	// Without Discard, Apply refuses an edit that is made meanwhile.
	move := Move{Repo: repo, From: from, To: next.Tree, Keep: p.Lock()}
	err = p.rehearse(ctx, git, repo, files, move)
	if err == nil {
		err = p.stage(ctx, git, repo, files, "")
	}
	if err != nil && first { // Nothing has changed.
		return p.drop(err)
	}
	if err == nil {
		mergeStep("move-indexed")
		if err = Apply(ctx, git, move); errors.Is(err, gitcmd.ErrIndexLocked) {
			return errMerge // Git can have written files.
		}
	}
	if errors.As(err, new(*InTheWayError)) && !begun && p.stage(ctx, git, repo, m, "") == nil {
		return p.drop(err) // Only the stages were gone.
	}
	if err != nil {
		return err
	}
	mergeStep("move-applied")
	if p.stage(ctx, git, repo, next, "") != nil {
		return errMerge // Not an ErrIndexLocked: the files have changed.
	}
	mergeStep("move-staged")
	p.turn.entry.Merge = &next
	return nil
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
