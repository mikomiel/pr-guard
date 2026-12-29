package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// Why a merge was refused or did not end. A local file that is in the way is an
// *InTheWayError.
var (
	ErrMergeUnresolved = Refusal("an interrupted merge cannot be finished safely, ask the operator")
	errInProgress      = Refusal("a Git merge, rebase, cherry-pick or revert is in progress in the workspace")
	errUnmerged        = Refusal("the index of the workspace has a conflict that pr-guard did not make")
	errMergePath       = Refusal("a file in conflict has a path that is not UTF-8")
	errMergeUnsafePath = Refusal("a file in conflict has a path with control or invisible characters")
	errHeadMoved       = Refusal("HEAD of the workspace has moved during the refresh, call refresh again")
	errNoPath          = Refusal("the target branch conflicts with the workspace and Git names no file, " +
		"prepare a new workspace and copy your changes into it")
	errMerge = errors.New("cannot merge the target branch")
)

var mergeStep = func(string) {} // Tests act between two steps.

// Merging is one move of the commit of a workspace. It is stored before the
// first change and removed when HEAD is at Commit. A merge with conflicts has no
// Commit and stays, for a person to resolve it or to abort it.
type Merging struct {
	Head   string `json:"head"`            // HEAD before the move.
	Commit string `json:"commit,omitzero"` // HEAD after it.
	Base   string `json:"base"`            // The commit of the target branch that is merged.
	// The caller must push Commit. Until ClearUnpushed, the workspace is
	// unresolved.
	Send bool `json:"send,omitzero"`
	// The rest is set only for a merge with conflicts.
	Tree      string   `json:"tree,omitzero"` // The result, with markers in text conflicts.
	Conflicts []string `json:"conflicts,omitzero"`
	// Paths in Conflicts that mergeTree merged cleanly, kept in Conflicts
	// because an earlier resolution's inputs changed.
	Returned []string `json:"returned,omitzero"`
	Stages   string   `json:"stages,omitzero"` // Input of "update-index --index-info".
	Held     bool     `json:"held,omitzero"`   // The files and the index have the conflicts.
	// An abort has begun to write, so the files are no resolution any more.
	Aborting bool `json:"aborting,omitzero"`
	// The same merge with a newer Base, while the files move to it. Only Resume
	// ends this.
	Next *Merging `json:"next,omitzero"`
	// Only in Next, if files were edited: Tree of the held merge with the edits.
	Saved string `json:"saved,omitzero"`
	// Only in Next, if edits are carried: Tree of Next overlaid with them.
	Carried string `json:"carried,omitzero"`
}

// Waiting reports whether the move is a merge with conflicts that waits for a
// person.
func (m *Merging) Waiting() bool { return m != nil && m.Commit == "" }

// valid reports whether a stored move has what each user of it needs.
func (m *Merging) valid() bool {
	n := m.Next
	return contract.IsCommit(m.Head) && contract.IsCommit(m.Base) &&
		(m.Saved == "" || contract.IsCommit(m.Saved)) && (m.Carried == "" || contract.IsCommit(m.Carried)) &&
		(contract.IsCommit(m.Commit) || m.Waiting() && contract.IsCommit(m.Tree) && len(m.Conflicts) > 0) &&
		(n == nil || m.Waiting() && m.Held && !m.Aborting &&
			n.Waiting() && n.Held && !n.Aborting && n.Next == nil && n.Head == m.Head && n.valid())
}

// result is what the files have after the move.
func (m Merging) result() string {
	if m.Commit == "" {
		return m.Tree
	}
	return m.Commit
}

// mergeRef keeps the tree of a held merge from a "git gc" in a workspace, and
// during a move the trees of both merges.
func (p *Publication) mergeRef() string { return "refs/pr-guard/merge/" + p.View.Handle }

// commitRef keeps a non-waiting merge commit from a "git gc" without replacing
// the held merge's ref before the new record is durable.
func (p *Publication) commitRef() string { return "refs/pr-guard/commit/" + p.View.Handle }

// PlanMerge computes the merge of target into start, a commit that has head,
// the commit of the workspace. It changes nothing in the workspace. The result
// is target if start is in its history, start if it has target already, and
// else a merge commit with env as author and committer. A merge with conflicts
// has them in Conflicts and no Commit: the caller takes over start, if it is not
// head, and then holds the merge. A local file that the move would change is an
// *InTheWayError.
func (p *Publication) PlanMerge(ctx context.Context, git *gitcmd.Runner, head, start, target string,
	env []string) (Merging, error) {
	m := Merging{Head: head, Commit: start, Base: target}
	dir := p.View.Clone.Dir
	current, err := IsAncestor(ctx, git, dir, target, start)
	if err != nil {
		return m, hideMerge(ctx, err)
	}
	if !current {
		forward, err := IsAncestor(ctx, git, dir, start, target)
		if err != nil {
			return m, hideMerge(ctx, err)
		}
		m.Commit = target
		if !forward {
			tree, conflicts, stages, err := mergeTree(ctx, git, p.View.Clone, start, target)
			if err != nil {
				return m, hideMerge(ctx, err)
			}
			if conflicts != nil {
				m.Commit, m.Tree, m.Conflicts, m.Stages = "", tree, conflicts, stages
			} else {
				// commit-tree only writes an object. No ref names it yet.
				out, err := git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Env: env, Stdin: []byte("Merge the target branch\n"),
					Args: []string{"commit-tree", tree, "-p", start, "-p", target}})
				if err != nil {
					return m, hideMerge(ctx, err)
				}
				m.Commit = strings.TrimSpace(string(out))
			}
		}
	}
	if m.Commit == head {
		return m, nil
	}
	return m, hideMerge(ctx, p.blocked(ctx, git, m))
}

// blocked returns why the workspace cannot take the move. A file that the move
// changes must be as in HEAD, so that an interrupted move can be told from an
// edit.
func (p *Publication) blocked(ctx context.Context, git *gitcmd.Runner, m Merging) error {
	repo, err := p.View.Worktree()
	if err != nil {
		return err
	}
	if inProgress, err := gitcmd.InProgress(repo.GitDir); inProgress || err != nil {
		return errInProgress
	}
	f, err := readMove(ctx, git, repo, m)
	if err != nil {
		return err
	}
	if len(f.unmerged) > 0 {
		return errUnmerged
	}
	blocked := &InTheWayError{}
	for _, name := range f.paths {
		same, err := f.same(name, f.head[name])
		if err != nil {
			return err
		}
		if !same {
			tracked := f.head[name] != entry{} || f.index[name] != entry{}
			blocked.Files = append(blocked.Files, Obstacle{name, tracked})
		}
	}
	if len(blocked.Files) > 0 {
		return blocked
	}
	// This finds ignored files and other repositories that are in the way.
	_, err = check(ctx, listingRun(ctx, git, repo), Move{Repo: repo, From: m.Head, To: m.result()})
	return err
}

// plainName returns the path of a file that Git has named "path~commit", because
// a directory is in its place. The stages and the tree have the long name.
func plainName(name, ours, theirs string) string {
	if at := strings.LastIndexByte(name, '~'); at > 0 &&
		(strings.HasPrefix(name[at+1:], ours) || strings.HasPrefix(name[at+1:], theirs)) {
		return name[:at]
	}
	return name
}

// Conflicts reports whether PlanMerge finds conflicts between the commits, which
// the clone must have. It looks at no workspace. Git writes objects of the result
// to the clone, which no ref names.
func Conflicts(ctx context.Context, git *gitcmd.Runner, clone gitcmd.Repo, start, target string) (bool, error) {
	_, conflicts, _, err := mergeTree(ctx, git, clone, start, target)
	if err != nil {
		return false, hideMerge(ctx, err)
	}
	return conflicts != nil, nil
}

// mergeTree merges two commits in the bare clone. No file of a workspace is
// there, and gitcmd takes attributes from the empty tree. For conflicts, it also
// returns their stages as input of "update-index --index-info". A file with a
// directory or another type in its place has the name "path~commit".
func mergeTree(ctx context.Context, git *gitcmd.Runner, bare gitcmd.Repo, ours, theirs string) (string, []string, string, error) {
	out, err := listingRun(ctx, git, bare)("merge-tree", "--write-tree", "-z", "--messages", ours, theirs)
	var exit *gitcmd.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.Code != 1) { // 1 means conflicts.
		return "", nil, "", err
	}
	// The tree, "mode id stage\tpath" for each stage of a conflict, an empty
	// record and the messages.
	records := strings.Split(out, "\x00")
	var conflicts []string
	var stages strings.Builder
	add := func(name string) error {
		if !fs.ValidPath(name) {
			return errMergePath
		}
		if !contract.IsPath(name) {
			return errMergeUnsafePath
		}
		if !slices.Contains(conflicts, name) {
			conflicts = append(conflicts, name)
		}
		return nil
	}
	i := 1
	for ; i < len(records) && records[i] != ""; i++ {
		if _, name, ok := strings.Cut(records[i], "\t"); ok {
			if !slices.Contains(conflicts, name) {
				// It removes the merged entry, which the stages replace.
				fmt.Fprintf(&stages, "0 %s\t%s\x00", strings.Repeat("0", len(ours)), name)
			}
			if err := add(name); err != nil {
				return "", nil, "", err
			}
			stages.WriteString(records[i] + "\x00")
		}
	}
	if !contract.IsCommit(records[0]) || err == nil && len(conflicts) > 0 {
		return "", nil, "", errMerge
	}
	if err == nil {
		return records[0], nil, "", nil
	}
	// Some conflicts have no stage. Each message is the number of its paths, the
	// paths, the type and a text. It can also name the old path of a file that has
	// a stage at its new one. Nothing is there, so it needs no person.
	staged := slices.Clone(conflicts)
	same := func(name string) func(string) bool {
		return func(other string) bool { return plainName(other, ours, theirs) == plainName(name, ours, theirs) }
	}
	var there map[string]bool
	for i++; i < len(records); {
		n, failed := strconv.Atoi(records[i])
		if failed != nil || n < 0 || n > len(records)-i-3 {
			break
		}
		names := records[i+1 : i+1+n]
		if strings.HasPrefix(records[i+1+n], "CONFLICT") {
			known := slices.ContainsFunc(names, func(name string) bool { return slices.ContainsFunc(staged, same(name)) })
			if known && there == nil {
				out, err := listingRun(ctx, git, bare)("ls-tree", "-r", "-t", "-z", "--name-only", "--full-tree", records[0])
				if err != nil {
					return "", nil, "", err
				}
				there = map[string]bool{}
				for name := range strings.SplitSeq(out, "\x00") {
					there[name] = true
				}
			}
			for _, name := range names {
				// The path that a file was moved from is the same conflict.
				if known && (!there[name] || slices.ContainsFunc(staged, same(name))) {
					continue
				}
				if err := add(name); err != nil {
					return "", nil, "", err
				}
			}
		}
		i += n + 3
	}
	if len(conflicts) == 0 {
		return "", nil, "", errNoPath
	}
	return records[0], conflicts, stages.String(), nil
}

// Merging returns the move that was interrupted, or nil.
func (p *Publication) Merging() *Merging { return p.turn.entry.Merge }

// write persists the record without renewing the lease of the holder.
func (t *turn) write() error {
	if t.lock.Write(recordVersion, t.entry) != nil {
		return ErrUncertain
	}
	return nil
}

// Merge moves the workspace as planned: the files and the index, then HEAD, and
// Base becomes the base of the workspace. A merge with conflicts moves only the
// files and the index and is then held. It pushes nothing. After an
// *InTheWayError, errHeadMoved or gitcmd.ErrIndexLocked nothing has changed.
func (p *Publication) Merge(ctx context.Context, git *gitcmd.Runner, m Merging) error {
	// The files of another merge would lose their record. Only the commit of the
	// held one goes on from it.
	if held := p.turn.entry.Merge; held != nil && !(held.Waiting() && !m.Waiting() && m.Tree == held.Tree) {
		return ErrPending
	}
	ref := p.mergeRef()
	if !m.Waiting() {
		ref = p.commitRef()
	}
	if _, err := git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Args: []string{"update-ref", ref, m.result()}}); err != nil {
		return hideMerge(ctx, err)
	}
	callMergeStep(ctx, "pinned")
	p.turn.entry.Merge = &m
	if err := p.turn.write(); err != nil {
		return err
	}
	callMergeStep(ctx, "recorded")
	return p.move(ctx, git, true)
}

// Resume finishes the recorded move from what the workspace shows.
func (p *Publication) Resume(ctx context.Context, git *gitcmd.Runner) error {
	return p.move(ctx, git, false)
}

// move is Resume. first says that nothing of the move has run, so a workspace
// that cannot take it leaves no record.
func (p *Publication) move(ctx context.Context, git *gitcmd.Runner, first bool) error {
	m := *p.turn.entry.Merge
	repo, err := p.View.Worktree()
	if err != nil {
		if first {
			err = p.drop(ctx, git, err)
		}
		return err
	}
	if inProgress, err := gitcmd.InProgress(repo.GitDir); inProgress || err != nil {
		if first {
			return p.drop(ctx, git, errInProgress)
		}
		return errInProgress
	}
	out, err := listingRun(ctx, git, repo)("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		if first {
			err = p.drop(ctx, git, err) // An index.lock stops this read too.
		}
		return hideMerge(ctx, err)
	}
	switch head := strings.TrimSpace(out); {
	case head == m.Commit:
	case head == m.Head:
		if err := p.advance(ctx, git, repo, m, first); err != nil {
			return hideMerge(ctx, err)
		}
	case first:
		return p.drop(ctx, git, errHeadMoved)
	case m.Held:
		return ErrOtherHead
	default:
		return ErrMergeUnresolved
	}
	if m.Waiting() {
		p.turn.entry.Merge.Held = true
		return p.turn.accept()
	}
	p.rebase(m)
	if err := p.turn.accept(); err != nil {
		return err
	}
	p.dropRef(ctx, git)
	return nil
}

// dropRef lets gc remove the objects of an ended merge, which nothing needs any
// more. A ref that stays does no harm.
func (p *Publication) dropRef(ctx context.Context, git *gitcmd.Runner) {
	git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Args: []string{"update-ref", "-d", p.mergeRef()}})
	git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Args: []string{"update-ref", "-d", p.commitRef()}})
}

// drop takes out the record of a move that has written nothing, for cause. A
// held merge stays held.
func (p *Publication) drop(ctx context.Context, git *gitcmd.Runner, cause error) error {
	if held := p.turn.entry.Merge; held.Held {
		hadNext := held.Next != nil
		held.Commit, held.Send, held.Next = "", false, nil
		if err := p.turn.write(); err != nil {
			return err
		}
		git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Args: []string{"update-ref", "-d", p.commitRef()}})
		if hadNext {
			git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Args: []string{"update-ref", p.mergeRef(), held.Tree}})
		}
	} else {
		p.turn.entry.Merge = nil
		if err := p.turn.write(); err != nil {
			return err
		}
		p.dropRef(ctx, git)
	}
	return cause
}

func (p *Publication) advance(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging, first bool) error {
	switch {
	case m.Next != nil:
		return p.carry(ctx, git, repo, m, first)
	case m.Held && m.Waiting(): // Its files are with the client now.
		return nil
	case m.Conflicts != nil && !m.Waiting():
		// The commit has the files of the workspace. Only the index and HEAD follow.
		_, err := git.Run(ctx, gitcmd.Command{Repo: repo, Keep: p.Lock(), Args: []string{"read-tree", m.Commit}})
		switch {
		case errors.Is(err, gitcmd.ErrIndexLocked) && first: // Nothing has changed.
			return p.drop(ctx, git, err)
		case err != nil:
			return err
		}
		callMergeStep(ctx, "indexed")
		return p.moveHead(ctx, git, repo, m)
	}
	f, err := readMove(ctx, git, repo, m)
	if err != nil {
		return err
	}
	// The stages come after all files.
	if m.Waiting() && f.staged(m.Conflicts) {
		return nil
	}
	applied, err := f.all(f.tree, f.same)
	if err != nil {
		return err
	}
	if !applied {
		if first {
			// The workspace can have changed since PlanMerge.
			if err := p.blocked(ctx, git, m); err != nil {
				return p.drop(ctx, git, err)
			}
		} else if before, err := f.all(f.head, f.same); err != nil || !before {
			// Only this proves that Git wrote nothing. A file that it removed or
			// wrote in part looks like an edit.
			return errors.Join(ErrMergeUnresolved, err)
		}
		err := Apply(ctx, git, Move{Repo: repo, From: m.Head, To: m.result(), Keep: p.Lock()})
		var blocked *InTheWayError
		if errors.As(err, &blocked) {
			return p.drop(ctx, git, err)
		}
		// Another program has the lock, or Git was stopped and left it. Git writes
		// the files before the index, so the files show whether it wrote something.
		if errors.Is(err, gitcmd.ErrIndexLocked) {
			if before, failed := f.all(f.head, f.disk); failed == nil && before {
				return p.drop(ctx, git, err)
			}
			return errMerge
		}
		if err != nil {
			return err
		}
	}
	callMergeStep(ctx, "applied")
	if m.Waiting() {
		if err := p.stage(ctx, git, repo, m, ""); err != nil {
			return err
		}
		callMergeStep(ctx, "staged")
		return nil
	}
	return p.moveHead(ctx, git, repo, m)
}

// moveHead moves HEAD only from the commit that was merged.
func (p *Publication) moveHead(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging) error {
	if _, err := git.Run(ctx, gitcmd.Command{Repo: repo, Keep: p.Lock(),
		Args: []string{"update-ref", "HEAD", m.Commit, m.Head}}); err != nil {
		return errMerge // Not an ErrIndexLocked: the files have changed.
	}
	callMergeStep(ctx, "moved")
	return nil
}

// rebase records that the workspace has the move.
func (p *Publication) rebase(m Merging) {
	refreshed := m.Commit
	if refreshed == m.Base {
		refreshed = ""
	}
	p.turn.entry.Merge, p.turn.entry.Base, p.turn.entry.Refreshed = nil, m.Base, refreshed
	p.View.Base, p.View.entry.Base, p.View.entry.Refreshed = m.Base, m.Base, refreshed
	p.turn.entry.Unpushed = ""
	if m.Send {
		p.turn.entry.Unpushed = m.Commit
	}
}

// Unpushed is the commit that a refresh had to push and that no read has shown
// on the remote branch yet, or "".
func (p *Publication) Unpushed() string { return p.turn.entry.Unpushed }

// ClearUnpushed records that the push needs no more confirmation.
func (p *Publication) ClearUnpushed() error {
	if p.turn.entry.Unpushed == "" {
		return nil
	}
	p.turn.entry.Unpushed = ""
	return p.Store(p.Record())
}

func listingRun(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo) func(...string) (string, error) {
	return func(args ...string) (string, error) {
		out, err := git.Run(ctx, gitcmd.Command{Repo: repo, Args: args, MaxOutput: maxListing})
		return string(out), err
	}
}

// hideMerge keeps refusals. Other errors can hold a path.
func hideMerge(ctx context.Context, err error) error {
	var refusal Refusal
	var blocked *InTheWayError
	var outside OutsideError
	var edited EditedError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &blocked):
		return blocked
	case errors.As(err, &outside):
		return outside
	case errors.As(err, &edited):
		return edited
	case errors.As(err, &refusal):
		return refusal
	case errors.Is(err, ErrUncertain):
		return ErrUncertain
	case errors.Is(err, gitcmd.ErrIndexLocked):
		return gitcmd.ErrIndexLocked
	}
	return Hide(ctx, errMerge, err)
}

// moveFiles is what HEAD, the result and the workspace have at the paths of a
// move.
type moveFiles struct {
	dir               string
	head, tree, index map[string]entry
	unmerged          map[string]bool
	paths             []string // Changed by the move or in conflict, sorted.
}

func readMove(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging) (*moveFiles, error) {
	f := &moveFiles{dir: repo.WorkTree}
	run := listingRun(ctx, git, repo)
	var err error
	if f.head, _, err = listing(run, 2, "ls-tree", "-r", "-z", "--full-tree", m.Head); err != nil {
		return nil, err
	}
	if f.tree, _, err = listing(run, 2, "ls-tree", "-r", "-z", "--full-tree", m.result()); err != nil {
		return nil, err
	}
	if f.index, f.unmerged, err = listing(run, 1, "ls-files", "--stage", "-z"); err != nil {
		return nil, err
	}
	paths := maps.Clone(f.head)
	maps.Copy(paths, f.tree)
	for name := range paths {
		if f.head[name] != f.tree[name] {
			f.paths = append(f.paths, name)
		}
	}
	f.paths = append(f.paths, m.Conflicts...)
	slices.Sort(f.paths)
	f.paths = slices.Compact(f.paths)
	return f, nil
}

// OnDisk returns what is at a path, or nil. Below a link or a file there is
// nothing of the workspace.
func OnDisk(root *os.Root, name string) (fs.FileInfo, error) {
	for i := range len(name) {
		if name[i] != '/' {
			continue
		}
		parent, err := root.Lstat(name[:i])
		if errors.Is(err, fs.ErrNotExist) || err == nil && !parent.IsDir() {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

// disk says whether a path on disk is as in want.
func (f *moveFiles) disk(name string, want entry) (bool, error) {
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	info, err := OnDisk(root, name)
	switch {
	case err != nil:
		return false, err
	case info == nil:
		return want == entry{}, nil
	case want == entry{} || want.mode == submodule:
		return info.IsDir(), nil
	}
	same, err := (&guard{root: root}).same(name, info, want)
	if err != nil {
		return false, fmt.Errorf("read %.200q: %w", name, err)
	}
	return same, nil
}

// same says whether index and disk are as in want at a path.
func (f *moveFiles) same(name string, want entry) (bool, error) {
	if f.index[name] != want {
		return false, nil
	}
	return f.disk(name, want)
}

// all says whether is, which is same or disk, holds at all paths of the move.
func (f *moveFiles) all(tree map[string]entry, is func(string, entry) (bool, error)) (bool, error) {
	for _, name := range f.paths {
		if ok, err := is(name, tree[name]); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}
