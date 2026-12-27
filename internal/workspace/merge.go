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
	errUnmerged        = Refusal("the index of the workspace has a conflict that pr-guard did not make")
	errMergePath       = Refusal("a file in conflict has a path that is not UTF-8")
	errHeadMoved       = Refusal("HEAD of the workspace has moved during the refresh, call refresh again")
	errNoPath          = Refusal("the target branch conflicts with the workspace and Git names no file, " +
		"prepare a new workspace and copy your changes into it")
	errMerge = errors.New("cannot merge the target branch")
)

var mergeStep = func(string) {} // Tests act between two steps.

// Merging is one move of the commit of a workspace. It is stored before the
// first change and removed when HEAD is at Commit.
type Merging struct {
	Head   string `json:"head"`   // HEAD before the move.
	Commit string `json:"commit"` // HEAD after it.
	Base   string `json:"base"`   // The commit of the target branch that Commit contains.
	// The caller must push Commit. Until ClearUnpushed, the workspace is
	// unresolved.
	Send bool `json:"send,omitzero"`
}

// PlanMerge computes the merge of target into start, a commit that has head,
// the commit of the workspace. It changes nothing in the workspace. The result
// is target if start is in its history, start if it has target already, and
// else a merge commit with env as author and committer. conflicts has the files
// that need a person, and then there is no result. A local file that the move
// would change is an *InTheWayError.
func (p *Publication) PlanMerge(ctx context.Context, git *gitcmd.Runner, head, start, target string,
	env []string) (m Merging, conflicts []string, err error) {
	m = Merging{Head: head, Commit: start, Base: target}
	dir := p.View.Clone.Dir
	current, err := IsAncestor(ctx, git, dir, target, start)
	if err != nil {
		return m, nil, hideMerge(ctx, err)
	}
	if !current {
		forward, err := IsAncestor(ctx, git, dir, start, target)
		if err != nil {
			return m, nil, hideMerge(ctx, err)
		}
		m.Commit = target
		if !forward {
			var tree string
			if tree, conflicts, err = mergeTree(ctx, git, p.View.Clone, start, target); err != nil || conflicts != nil {
				return m, conflicts, hideMerge(ctx, err)
			}
			// commit-tree only writes an object. No ref names it yet.
			out, err := git.Run(ctx, gitcmd.Command{Repo: p.View.Clone, Env: env, Stdin: []byte("Merge the target branch\n"),
				Args: []string{"commit-tree", tree, "-p", start, "-p", target}})
			if err != nil {
				return m, nil, hideMerge(ctx, err)
			}
			m.Commit = strings.TrimSpace(string(out))
		}
	}
	if m.Commit == head {
		return m, nil, nil
	}
	return m, nil, hideMerge(ctx, p.blocked(ctx, git, m))
}

// blocked returns why the workspace cannot take the move. A file that the move
// changes must be as in HEAD, so that an interrupted move can be told from an
// edit.
func (p *Publication) blocked(ctx context.Context, git *gitcmd.Runner, m Merging) error {
	repo, err := p.View.Worktree()
	if err != nil {
		return err
	}
	f, err := readMove(ctx, git, repo, m)
	if err != nil {
		return err
	}
	if f.unmerged {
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
	_, err = check(ctx, listingRun(ctx, git, repo), Move{Repo: repo, From: m.Head, To: m.Commit})
	return err
}

// mergeTree merges two commits in the bare clone. No file of a workspace is
// there, and gitcmd takes attributes from the empty tree.
func mergeTree(ctx context.Context, git *gitcmd.Runner, bare gitcmd.Repo, ours, theirs string) (string, []string, error) {
	out, err := listingRun(ctx, git, bare)("merge-tree", "--write-tree", "-z", "--messages", ours, theirs)
	var exit *gitcmd.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.Code != 1) { // 1 means conflicts.
		return "", nil, err
	}
	// The tree, "mode id stage\tpath" for each stage of a conflict, an empty
	// record and the messages.
	records := strings.Split(out, "\x00")
	var conflicts []string
	// A file with a directory in its place gets the name "path~commit".
	plain := func(name string) string {
		if at := strings.LastIndexByte(name, '~'); at > 0 &&
			(strings.HasPrefix(name[at+1:], ours) || strings.HasPrefix(name[at+1:], theirs)) {
			return name[:at]
		}
		return name
	}
	add := func(name string) error {
		name = plain(name)
		if !fs.ValidPath(name) {
			return errMergePath
		}
		if !slices.Contains(conflicts, name) {
			conflicts = append(conflicts, name)
		}
		return nil
	}
	i := 1
	for ; i < len(records) && records[i] != ""; i++ {
		if _, name, ok := strings.Cut(records[i], "\t"); ok {
			if err := add(name); err != nil {
				return "", nil, err
			}
		}
	}
	if !contract.IsCommit(records[0]) || err == nil && len(conflicts) > 0 {
		return "", nil, errMerge
	}
	if err == nil {
		return records[0], nil, nil
	}
	// Some conflicts have no stage. Each message is the number of its paths, the
	// paths, the type and a text. It can also name the old path of a file that has
	// a stage at its new one. Nothing is there, so it needs no person.
	staged := slices.Clone(conflicts)
	var there map[string]bool
	for i++; i < len(records); {
		n, failed := strconv.Atoi(records[i])
		if failed != nil || n < 0 || n > len(records)-i-3 {
			break
		}
		names := records[i+1 : i+1+n]
		if strings.HasPrefix(records[i+1+n], "CONFLICT") {
			known := slices.ContainsFunc(names, func(name string) bool { return slices.Contains(staged, plain(name)) })
			if known && there == nil {
				out, err := listingRun(ctx, git, bare)("ls-tree", "-r", "-t", "-z", "--name-only", "--full-tree", records[0])
				if err != nil {
					return "", nil, err
				}
				there = map[string]bool{}
				for name := range strings.SplitSeq(out, "\x00") {
					there[name] = true
				}
			}
			for _, name := range names {
				if known && !there[name] {
					continue
				}
				if err := add(name); err != nil {
					return "", nil, err
				}
			}
		}
		i += n + 3
	}
	if len(conflicts) == 0 {
		return "", nil, errNoPath
	}
	return records[0], conflicts, nil
}

// Merging returns the move that was interrupted, or nil.
func (p *Publication) Merging() *Merging { return p.turn.entry.Merge }

// Merge moves the workspace as planned: the files and the index, then HEAD, and
// Base becomes the base of the workspace. It pushes nothing. After an
// *InTheWayError, errHeadMoved or gitcmd.ErrIndexLocked nothing has changed.
func (p *Publication) Merge(ctx context.Context, git *gitcmd.Runner, m Merging) error {
	p.turn.entry.Merge = &m
	if err := p.turn.accept(); err != nil {
		return err
	}
	mergeStep("recorded")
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
			err = p.drop(err)
		}
		return err
	}
	out, err := listingRun(ctx, git, repo)("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		if first {
			err = p.drop(err) // An index.lock stops this read too.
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
		return p.drop(errHeadMoved)
	default:
		return ErrMergeUnresolved
	}
	p.rebase(m)
	return p.turn.accept()
}

// drop takes out the record of a move that has written nothing, for cause.
func (p *Publication) drop(cause error) error {
	p.turn.entry.Merge = nil
	if err := p.turn.accept(); err != nil {
		return err
	}
	return cause
}

func (p *Publication) advance(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging, first bool) error {
	f, err := readMove(ctx, git, repo, m)
	if err != nil {
		return err
	}
	applied, err := f.all(f.tree, f.same)
	if err != nil {
		return err
	}
	if !applied {
		if first {
			// The workspace can have changed since PlanMerge.
			if err := p.blocked(ctx, git, m); err != nil {
				return p.drop(err)
			}
		} else if before, err := f.all(f.head, f.same); err != nil || !before {
			// Only this proves that Git wrote nothing. A file that it removed or
			// wrote in part looks like an edit.
			return errors.Join(ErrMergeUnresolved, err)
		}
		err := Apply(ctx, git, Move{Repo: repo, From: m.Head, To: m.Commit, Keep: p.Lock()})
		var blocked *InTheWayError
		if errors.As(err, &blocked) {
			return p.drop(err)
		}
		// Another program has the lock, or Git was stopped and left it. Git writes
		// the files before the index, so the files show whether it wrote something.
		if errors.Is(err, gitcmd.ErrIndexLocked) {
			if before, failed := f.all(f.head, f.disk); failed == nil && before {
				return p.drop(err)
			}
			return errMerge
		}
		if err != nil {
			return err
		}
	}
	mergeStep("applied")
	// It moves only from the commit that was merged.
	if _, err := git.Run(ctx, gitcmd.Command{Repo: repo, Keep: p.Lock(),
		Args: []string{"update-ref", "HEAD", m.Commit, m.Head}}); err != nil {
		return errMerge // Not an ErrIndexLocked: the files have changed.
	}
	mergeStep("moved")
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
	switch {
	case err == nil:
		return nil
	case errors.As(err, &blocked):
		return blocked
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
	unmerged          bool
	paths             []string // Changed by the move, sorted.
}

func readMove(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, m Merging) (*moveFiles, error) {
	f := &moveFiles{dir: repo.WorkTree}
	run := listingRun(ctx, git, repo)
	var err error
	if f.head, _, err = listing(run, 2, "ls-tree", "-r", "-z", "--full-tree", m.Head); err != nil {
		return nil, err
	}
	if f.tree, _, err = listing(run, 2, "ls-tree", "-r", "-z", "--full-tree", m.Commit); err != nil {
		return nil, err
	}
	var unmerged map[string]bool
	if f.index, unmerged, err = listing(run, 1, "ls-files", "--stage", "-z"); err != nil {
		return nil, err
	}
	f.unmerged = len(unmerged) > 0
	paths := maps.Clone(f.head)
	maps.Copy(paths, f.tree)
	for name := range paths {
		if f.head[name] != f.tree[name] {
			f.paths = append(f.paths, name)
		}
	}
	slices.Sort(f.paths)
	return f, nil
}

// disk says whether a path on disk is as in want.
func (f *moveFiles) disk(name string, want entry) (bool, error) {
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	// Below a link or a file there is nothing of the workspace.
	for i := range len(name) {
		if name[i] != '/' {
			continue
		}
		parent, err := root.Lstat(name[:i])
		if errors.Is(err, fs.ErrNotExist) || err == nil && !parent.IsDir() {
			return want == entry{}, nil
		}
		if err != nil {
			return false, err
		}
	}
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return want == entry{}, nil
	case err != nil:
		return false, err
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
