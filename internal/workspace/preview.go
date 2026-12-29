package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

// ErrUnprepared says that the preparation or the removal of a workspace has no
// confirmed end.
var ErrUnprepared = errors.New("the preparation or removal of the workspace is unresolved")

// ErrOtherHead refuses a HEAD that pr-guard did not make. It names no command: the
// clone cannot tell where a commit comes from.
var ErrOtherHead = Refusal("HEAD is not the commit that the workspace is based on, ask the operator")

var (
	errMoved   = Refusal("the directory of the workspace is no longer the worktree that was made, ask the operator")
	errPreview = errors.New("cannot read the workspace")
	errTip     = errors.New("cannot read the remote branch")
)

// Branch is the branch of the forge for a workspace. A preview reports its tip.
func Branch(handle string) string { return handle }

// Tip returns the commit of a branch of r, or contract.TipAbsent. repo is the
// private clone. shadowed says that another ref is one that Git can update when
// it gets the branch name.
func (r Remote) Tip(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, branch string, limit time.Duration) (tip string, shadowed bool, err error) {
	if !r.Valid() {
		return "", false, errRemote
	}
	ref := "refs/heads/" + branch
	// Git lists every ref that ends with a pattern.
	out, err := git.Run(ctx, gitcmd.Command{Repo: repo, Env: r.Env(), Limit: limit,
		Args: []string{"ls-remote", "--refs", r.URL, ref, "refs/remotes/" + ref + "/HEAD"}})
	if err != nil {
		return "", false, err
	}
	tip = contract.TipAbsent
	for line := range strings.Lines(string(out)) {
		switch id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t"); name {
		case ref:
			if !contract.IsCommit(id) {
				return "", false, errTip
			}
			tip = id
		case "refs/" + ref, "refs/tags/" + ref, "refs/heads/" + ref, "refs/remotes/" + ref, "refs/remotes/" + ref + "/HEAD":
			shadowed = true
		}
	}
	return tip, shadowed, nil
}

// Clone is the private clone of the repository with this alias.
func Clone(stateDir, repository string) gitcmd.Repo {
	return gitcmd.Repo{Dir: filepath.Join(stateDir, "clones", repository+".git")}
}

// View is a workspace that a principal may preview.
type View struct {
	Handle, Repository, Base string
	Clone                    gitcmd.Repo // The private clone.

	stateDir, principal, workspaceDir string
	entry                             record // Its link and inode prove the worktree.
	worktree                          gitcmd.Repo
}

// Look finds the workspace of a handle. It waits for no write: a preview is a
// read. Only Report proves and reads its directory.
func Look(stateDir, workspaceDir, principal, handle string) (*View, error) {
	return LookIn(stateDir, Roots{Default: workspaceDir}, principal, handle)
}

// LookIn is like Look using per-repository workspace roots.
func LookIn(stateDir string, roots Roots, principal, handle string) (*View, error) {
	records, empty, err := openExistingRecords(stateDir)
	if err != nil {
		return nil, unavailable(err)
	}
	if empty {
		return nil, ErrUnknown
	}
	defer records.Close()
	entry, err := owned(records, principal, handle)
	if err != nil {
		return nil, err
	}
	dir := roots.Dir(entry.Repository)
	if dir == "" && roots.Any() {
		return nil, unavailable(errWorkspaceDir)
	}
	work, err := openWorkspaceRoot(dir)
	if err != nil {
		return nil, err
	}
	if work != nil {
		work.Close()
	}
	entry, err = current(records, handle, entry)
	switch {
	case errors.Is(err, fs.ErrNotExist): // Removed since it was read.
		return nil, ErrUnknown
	case err != nil:
		return nil, unavailable(err)
	}
	// Only a preparation leaves a record without an inode.
	if entry.Inode == 0 || entry.Removal != nil {
		if entry.Unresolved {
			return nil, ErrUnprepared
		}
		return nil, store.ErrBusy // current saw that it still runs.
	}
	return newView(stateDir, dir, principal, handle, entry), nil
}

// newView builds a View from a record already read and checked by the caller.
func newView(stateDir, workspaceDir, principal, handle string, entry record) *View {
	clone := Clone(stateDir, entry.Repository).Dir
	return &View{Handle: handle, Repository: entry.Repository, Base: entry.Base,
		Clone: gitcmd.Repo{Dir: clone}, stateDir: stateDir, principal: principal, workspaceDir: workspaceDir, entry: entry,
		worktree: gitcmd.Repo{Dir: clone, GitDir: filepath.Join(clone, "worktrees", handle), WorkTree: filepath.Join(workspaceDir, handle)}}
}

// Report reads the workspace and writes nothing. tip is empty if it is not known.
// Each name of checks is reported as missing: nothing has run it.
func (v *View) Report(ctx context.Context, git *gitcmd.Runner, tip string, checks []string) (contract.Report, error) {
	state, err := v.State(ctx, git, tip)
	if err != nil {
		return contract.Report{}, err
	}
	requirements := []contract.Requirement{}
	// The content of another commit is not in changes, so the report names it: the
	// snapshot also confirms it for a discard. A publication refuses it. A kill can
	// leave HEAD at the publication below the last one.
	if !v.Own(state.Head, v.entry.Publication) {
		requirements = append(requirements, contract.Requirement{Name: otherHead(state.Head), Evidence: "failed"})
	}
	for _, name := range checks {
		requirements = append(requirements, contract.Requirement{Name: name, Evidence: "missing"})
	}
	return contract.Report{
		Workspace: contract.Workspace{Repository: v.Repository, Base: v.Base, Handle: v.Handle},
		Tip:       tip, Snapshot: state.Snapshot, Changes: state.Changes, Requirements: requirements,
	}, nil
}

// otherHead is the requirement that a HEAD fails which pr-guard did not make. It is
// longer than the name of a check can be, so no check has the same name.
func otherHead(head string) string {
	return "HEAD must be a commit that pr-guard made, but it is " + head + ". The changes do not show what is in " +
		"that commit. publish does not send it, and retire with discard gives it up."
}

// Own reports whether pr-guard made head the commit of the workspace: the base,
// the result of the last refresh, also of an interrupted one, or a commit of the
// publication last.
func (v *View) Own(head string, last *Pending) bool {
	own := head == v.Base || head == v.entry.Refreshed || v.entry.Merge != nil && head == v.entry.Merge.Commit
	for p := last; p != nil; p = p.Previous {
		own = own || head == p.Commit
	}
	return own
}

// Refreshed is the commit that the last refresh left HEAD at, if it is not Base.
func (v *View) Refreshed() string { return v.entry.Refreshed }

// Worktree returns the Git directory and the work tree of the workspace, if its
// directory is still the worktree that was made.
func (v *View) Worktree() (gitcmd.Repo, error) {
	if location(v.workspaceDir, v.Handle, v.entry) == "" {
		return gitcmd.Repo{}, errMoved
	}
	return v.worktree, nil
}

// State is Take on the worktree. Its errors hold nothing private.
func (v *View) State(ctx context.Context, git *gitcmd.Runner, tip string) (State, error) {
	repo, err := v.Worktree()
	if err != nil {
		return State{}, err
	}
	state, err := Take(ctx, git, repo, tip)
	// The directory can change also while Take reads it.
	if _, moved := v.Worktree(); moved != nil {
		return State{}, moved
	}
	var refusal Refusal
	switch {
	case errors.As(err, &refusal):
		return State{}, err // It keeps the cause of the refusal.
	case errors.Is(err, gitcmd.ErrIndexLocked):
		return State{}, gitcmd.ErrIndexLocked
	case err != nil:
		return State{}, Hide(ctx, errPreview, err)
	}
	return state, nil
}

// Undo says how to move HEAD back to commit and keep the files. It is empty
// during a merge, when Git refuses a soft reset.
func (v *View) Undo(commit string) string {
	if _, err := os.Lstat(filepath.Join(v.worktree.GitDir, "MERGE_HEAD")); !errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return "undo it and keep its files with git reset --soft " + commit
}

// Renew renews the lease if label is the holder, after a preview was accepted.
// While a write holds the record, it leaves the lease to that write.
func (v *View) Renew(label string) error {
	if label == "" {
		return nil
	}
	records, err := store.OpenExisting(v.stateDir, recordKind)
	if err != nil {
		return unavailable(err)
	}
	defer records.Close()
	lock, err := lockShortly(records, v.Handle)
	if errors.Is(err, store.ErrBusy) {
		return nil
	} else if err != nil {
		return unavailable(err)
	}
	defer lock.Close()
	entry, err := owned(records, v.principal, v.Handle)
	if err != nil || entry.Holder != label {
		return err
	}
	return (&turn{lock, entry}).accept()
}
