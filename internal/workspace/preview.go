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

// ErrUnprepared says that the preparation of a workspace has no confirmed end.
var ErrUnprepared = errors.New("the preparation of the workspace is unresolved")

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
	records, err := store.Open(stateDir, recordKind)
	if err != nil {
		return nil, unavailable(err)
	}
	defer records.Close()
	entry, err := owned(records, principal, handle)
	if err != nil {
		return nil, err
	}
	entry, err = current(records, handle, entry)
	switch {
	case errors.Is(err, fs.ErrNotExist): // Removed since it was read.
		return nil, ErrUnknown
	case err != nil:
		return nil, unavailable(err)
	}
	// Only a preparation leaves a record without an inode.
	if entry.Inode == 0 {
		if entry.Unresolved {
			return nil, ErrUnprepared
		}
		return nil, store.ErrBusy // current saw that it still runs.
	}
	clone := filepath.Join(stateDir, "clones", entry.Repository+".git")
	return &View{Handle: handle, Repository: entry.Repository, Base: entry.Base,
		Clone: gitcmd.Repo{Dir: clone}, stateDir: stateDir, principal: principal, workspaceDir: workspaceDir, entry: entry,
		worktree: gitcmd.Repo{Dir: clone, GitDir: filepath.Join(clone, "worktrees", handle), WorkTree: filepath.Join(workspaceDir, handle)}}, nil
}

// Report reads the workspace and writes nothing. target is the target branch of
// its repository. tip is empty if it is not known. Each name of checks is
// reported as missing: nothing has run it.
func (v *View) Report(ctx context.Context, git *gitcmd.Runner, target, tip string, checks []string) (contract.Report, error) {
	// The directory can change after Look, also while Take reads it.
	moved := func() bool { return location(v.workspaceDir, v.Handle, v.entry) == "" }
	if moved() {
		return contract.Report{}, errMoved
	}
	state, err := Take(ctx, git, v.worktree, tip)
	var refusal Refusal
	switch {
	case moved():
		return contract.Report{}, errMoved
	case errors.As(err, &refusal):
		return contract.Report{}, err // It keeps the cause of the refusal.
	case errors.Is(err, gitcmd.ErrIndexLocked):
		return contract.Report{}, gitcmd.ErrIndexLocked
	case err != nil:
		return contract.Report{}, Hide(ctx, errPreview, err)
	// The changes are against HEAD, so they would not show what differs from the base.
	case state.Head != v.Base:
		return contract.Report{}, v.otherHead(ctx, git, target, state.Head)
	}
	requirements := []contract.Requirement{}
	for _, name := range checks {
		requirements = append(requirements, contract.Requirement{Name: name, Evidence: "missing"})
	}
	return contract.Report{
		Workspace: contract.Workspace{Repository: v.Repository, Base: v.Base, Handle: v.Handle},
		Tip:       tip, Snapshot: state.Snapshot, Changes: state.Changes, Requirements: requirements,
	}, nil
}

// otherHead refuses a HEAD that is not the base. It advises a reset only if the
// base is all that HEAD shares with the target branch: then the commits on top
// of it are not from that branch, as far as the clone knows it. After another move,
// the reset would give the files of other commits to this workspace, or make files
// of the base look deleted. The branch can be newer on the forge, so the text also
// says when not to reset.
func (v *View) otherHead(ctx context.Context, git *gitcmd.Runner, target, head string) error {
	out, err := git.Run(ctx, gitcmd.Command{Repo: v.Clone, Args: []string{"merge-base", "--all", head, targetRefs + "/" + target}})
	// Not errors.As: a refusal of the clone can wrap an exit status.
	if _, exit := err.(*gitcmd.ExitError); err != nil && !exit {
		return Hide(ctx, errPreview, err)
	}
	// During a merge, Git refuses a soft reset.
	_, merge := os.Lstat(filepath.Join(v.worktree.GitDir, "MERGE_HEAD"))
	if err != nil || string(out) != v.Base+"\n" || !errors.Is(merge, fs.ErrNotExist) {
		return Refusal("HEAD is not the commit that the workspace is based on, ask the operator")
	}
	return Refusal("the workspace has a commit that pr-guard did not make. " +
		"If it came from another branch, ask the operator. If not, " +
		"undo it and keep its files with git reset --soft " + v.Base)
}

// Renew renews the lease if label is the holder, after a preview was accepted.
// While a write holds the record, it leaves the lease to that write.
func (v *View) Renew(label string) error {
	if label == "" {
		return nil
	}
	records, err := store.Open(v.stateDir, recordKind)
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
