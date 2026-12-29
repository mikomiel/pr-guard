package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// ErrInterrupted says that only refresh can finish what an earlier request began.
const ErrInterrupted = Refusal("an earlier request on the held merge was interrupted, call refresh")

// OutsideError says that files have changed that the held merge does not have.
type OutsideError []string // Sorted.

func (e OutsideError) Error() string {
	return fmt.Sprintf("a file outside the merge has changed, the first is %.200q", e[0])
}

// Held checks a held merge before it is completed: HEAD and every file outside
// the merge are as the hold has left them. It returns the files of the merge,
// sorted, and those of them that are still on disk as the hold has written them.
// A file that Git has named "path~commit" can go to its path, over the directory
// that is there, so these are files of the merge too.
// The caller has seen that a merge is held.
func (p *Publication) Held(ctx context.Context, git *gitcmd.Runner) (paths, same []string, err error) {
	m := p.turn.entry.Merge
	switch {
	case !m.Waiting() || !m.Held || m.Aborting || m.Next != nil:
		return nil, nil, ErrInterrupted
	}
	_, f, err := p.held(ctx, git, *m, true)
	if err != nil {
		return nil, nil, hideMerge(ctx, err)
	}
	for _, name := range f.paths {
		unchanged, err := f.disk(name, f.tree[name])
		if err != nil {
			return nil, nil, hideMerge(ctx, err)
		}
		if unchanged {
			same = append(same, name)
		}
	}
	return f.paths, same, nil
}

// EditedError names a file that has changed since an abort or a move of a held
// merge was stopped.
type EditedError string

func (e EditedError) Error() string {
	return fmt.Sprintf("a file has changed since an earlier request was stopped, the first is %.200q", string(e))
}

// Abort brings back HEAD, index and files as they were before the held merge. It
// gives up edits in the files of the merge. It refuses if another file has
// changed, or with an *InTheWayError if it would change a local file, and then
// nothing has changed. A repeat finishes an abort that was interrupted, but
// gives an EditedError for a change that can be newer than the restore. The
// caller has seen that a merge is held.
func (p *Publication) Abort(ctx context.Context, git *gitcmd.Runner) error {
	m := *p.turn.entry.Merge
	if !m.Waiting() || m.Next != nil {
		return ErrInterrupted
	}
	repo, f, err := p.held(ctx, git, m, true)
	if err != nil {
		return hideMerge(ctx, err)
	}
	// Git writes the index after the files. With the mark and the index at HEAD,
	// Git has restored all files.
	finished := m.Aborting && !slices.ContainsFunc(f.paths, func(name string) bool {
		return f.unmerged[name] || f.index[name] != f.head[name]
	})
	if m.Aborting {
		for _, name := range f.paths {
			if newer, err := f.newer(name, finished); err != nil {
				return hideMerge(ctx, err)
			} else if newer {
				return EditedError(name)
			}
		}
	}
	// An interrupted hold can have written nothing, or everything but its stages.
	restore := !finished && (m.Held || m.Aborting || f.staged(m.Conflicts))
	if !finished && !restore {
		before, err := f.all(f.head, f.same)
		if err != nil {
			return hideMerge(ctx, err)
		}
		if !before {
			// A file that Git removed or wrote in part looks like an edit.
			if merged, err := f.all(f.tree, f.same); err != nil || !merged {
				return ErrMergeUnresolved
			}
			restore = true
		}
	}
	if restore {
		if err := p.restore(ctx, git, repo, m, f); err != nil {
			return hideMerge(ctx, err)
		}
	}
	p.turn.entry.Merge = nil
	if err := p.turn.accept(); err != nil {
		return err
	}
	p.dropRef(ctx, git)
	return nil
}

// newer says whether a file can have work that is newer than a stopped abort:
// content that is not from HEAD, nor, before the end of the restore, from the
// merge.
func (f *moveFiles) newer(name string, finished bool) (bool, error) {
	if f.unmerged[name] {
		return false, nil // The abort put the stage there, and Git has not ended.
	}
	head, tree, index := f.head[name], f.tree[name], f.index[name]
	if finished {
		tree = head
	}
	if index != head && index != tree {
		return true, nil
	}
	// While a stage is left, Git can have written a part of a file that the index
	// has from the merge.
	if index != head && f.staged(f.paths) {
		return false, nil
	}
	for _, want := range []entry{head, tree} {
		if same, err := f.disk(name, want); err != nil || same {
			return false, err
		}
	}
	return true, nil
}

// held reads a held merge that is as pr-guard left it outside of its files.
// With plain, these include the paths that a file "path~commit" can go to.
func (p *Publication) held(ctx context.Context, git *gitcmd.Runner, m Merging, plain bool) (gitcmd.Repo, *moveFiles, error) {
	repo, err := p.View.Worktree()
	if err != nil {
		return repo, nil, err
	}
	if inProgress, err := gitcmd.InProgress(repo.GitDir); inProgress || err != nil {
		return repo, nil, errInProgress
	}
	out, err := listingRun(ctx, git, repo)("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return repo, nil, err
	}
	if strings.TrimSpace(out) != m.Head {
		return repo, nil, ErrOtherHead
	}
	f, err := readMove(ctx, git, repo, m)
	if err != nil {
		return repo, nil, err
	}
	if plain {
		f.addPlain(m)
	}
	outside, err := f.outside(ctx, git, repo)
	if err == nil && len(outside) > 0 {
		err = OutsideError(outside)
	}
	return repo, f, err
}

// addPlain adds, for each conflict "path~commit", the path and the files below it.
func (f *moveFiles) addPlain(m Merging) {
	for _, made := range m.Conflicts {
		name := plainName(made, m.Head, m.Base)
		if name == made {
			continue
		}
		f.paths = append(f.paths, name)
		for below := range f.tree {
			if strings.HasPrefix(below, name+"/") {
				f.paths = append(f.paths, below)
			}
		}
	}
	slices.Sort(f.paths)
	f.paths = slices.Compact(f.paths)
}

// outside returns the files that are not of the move and differ from HEAD, in
// the index or on disk, and the new files that Git does not ignore.
func (f *moveFiles) outside(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo) ([]string, error) {
	out, err := listingRun(ctx, git, repo)("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	names := strings.Split(out, "\x00")
	for _, files := range []map[string]entry{f.head, f.index} {
		for name := range files {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var outside []string
	for _, name := range slices.Compact(names) {
		if _, ok := slices.BinarySearch(f.paths, name); ok || name == "" {
			continue
		}
		same, err := f.same(name, f.head[name])
		if err != nil {
			return nil, err
		}
		// An untracked file is in no tree, so it is never the same.
		if !same || f.head[name] == (entry{}) {
			outside = append(outside, name)
		}
	}
	return outside, ctx.Err()
}

// restore takes the files and the index back to HEAD.
func (p *Publication) restore(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging, f *moveFiles) error {
	// Some conflicts (such as returned clean-merged paths or stage-less
	// conflicts) have no stage in m.Stages. Add a stage when Tree and Head agree
	// so rehearse and "read-tree --reset -u" still restore edits made to them.
	staged := map[string]bool{}
	for rec := range strings.SplitSeq(m.Stages, "\x00") {
		if _, name, ok := strings.Cut(rec, "\t"); ok && name != "" {
			staged[name] = true
		}
	}
	hasChild := func(name string) bool {
		prefix := name + "/"
		for _, tree := range []map[string]entry{f.head, f.tree} {
			for key := range tree {
				if strings.HasPrefix(key, prefix) {
					return true
				}
			}
		}
		return false
	}
	var extra strings.Builder
	var untracked []Obstacle
	root, err := os.OpenRoot(repo.WorkTree)
	if err != nil {
		return err
	}
	defer root.Close()
	zero := strings.Repeat("0", len(m.Head))
	emptyID := ""
	for _, name := range f.paths {
		if f.head[name] != f.tree[name] || staged[name] || hasChild(name) {
			continue
		}
		e := f.head[name]
		if !f.unmerged[name] {
			if same, err := f.same(name, e); err != nil {
				return err
			} else if same {
				continue
			}
		}
		if !f.unmerged[name] && f.index[name] == (entry{}) {
			info, err := OnDisk(root, name)
			if err != nil {
				return err
			}
			if info != nil && !info.IsDir() {
				untracked = append(untracked, Obstacle{name, false})
				continue
			}
			if e == (entry{}) {
				continue
			}
		}
		if e == (entry{}) {
			if emptyID == "" {
				out, err := git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Args: []string{"hash-object", "-w", "--stdin"}})
				if err != nil {
					return err
				}
				emptyID = strings.TrimSpace(string(out))
			}
			e = entry{"100644", emptyID}
		}
		fmt.Fprintf(&extra, "0 %s\t%s\x00%s %s 1\t%s\x00", zero, name, e.mode, e.id, name)
	}
	if len(untracked) > 0 {
		return &InTheWayError{Files: untracked}
	}
	m.Stages += extra.String()
	back := Move{Repo: repo, From: m.Tree, To: m.Head, Discard: f.paths, Keep: p.Lock()}
	if err := p.rehearse(ctx, git, repo, m, back); err != nil {
		return err
	}
	// With the stages, Git restores also a conflict that the trees agree on.
	if err := p.stage(ctx, git, repo, m, ""); err != nil {
		return err
	}
	// The mark comes before Apply writes files, so that a stop cannot leave
	// restored files that pass for a resolution.
	p.turn.entry.Merge.Aborting = true
	if err := p.turn.write(); err != nil {
		return err
	}
	callMergeStep(ctx, "abort-staged")
	before := stamps(repo.WorkTree, f.paths)
	err = Apply(ctx, git, back)
	untouched := false
	var blocked *InTheWayError
	switch {
	case errors.As(err, &blocked):
		untouched = true
	case errors.Is(err, gitcmd.ErrIndexLocked):
		// A Git that was stopped can leave the lock after it wrote a part of
		// the files.
		if untouched = stamps(repo.WorkTree, f.paths) == before; !untouched {
			err = errMerge
		}
	}
	if err != nil {
		// After an earlier abort, the mark stays.
		if !m.Aborting && untouched {
			p.turn.entry.Merge.Aborting = false
			if writeErr := p.turn.write(); writeErr != nil {
				return writeErr
			}
		}
		return err
	}
	callMergeStep(ctx, "restored")
	after, err := readMove(ctx, git, repo, m)
	if err != nil {
		return err
	}
	after.addPlain(m)
	if before, err := after.all(after.head, after.same); err != nil || !before {
		return errors.Join(ErrMergeUnresolved, err)
	}
	return nil
}

// stamps changes when a file of paths is written or removed.
func stamps(dir string, paths []string) string {
	var all strings.Builder
	for _, name := range paths {
		if info, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			fmt.Fprintln(&all, name, info.Mode(), info.Size(), info.ModTime().UnixNano())
		}
	}
	return all.String()
}

// stage writes the stages of the conflicts into index, or into that of the
// workspace if it is empty.
func (p *Publication) stage(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging, index string) error {
	if m.Stages == "" {
		return nil
	}
	_, err := git.Run(ctx, gitcmd.Command{Repo: repo, Index: index, Stdin: []byte(m.Stages), Keep: p.Lock(),
		Args: []string{"update-index", "-z", "--index-info"}})
	return err
}

// rehearse returns why Apply would refuse the move after the stages. It writes
// them to a copy, so that a refusal leaves the index as it is.
func (p *Publication) rehearse(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging, move Move) error {
	temp, err := os.MkdirTemp("", "pr-guard-index-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	index := filepath.Join(temp, "index")
	data, err := os.ReadFile(filepath.Join(repo.GitDir, "index"))
	if err == nil {
		err = os.WriteFile(index, data, 0o600)
	}
	if err == nil {
		err = p.stage(ctx, git, repo, m, index)
	}
	if err != nil {
		return err
	}
	_, err = check(ctx, func(args ...string) (string, error) {
		out, err := git.Run(ctx, gitcmd.Command{Repo: repo, Index: index, Args: args, MaxOutput: maxListing})
		return string(out), err
	}, move)
	return err
}

// staged says whether the index has stages of names.
func (f *moveFiles) staged(names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return f.unmerged[name] })
}
