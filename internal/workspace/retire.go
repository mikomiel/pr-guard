package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

// Why Retire refused, beside the errors of each request for a workspace.
var (
	// ErrNotConfirmed says that discard is not the snapshot of the workspace.
	ErrNotConfirmed = errors.New("the workspace is not in the confirmed state")
	// ErrInUse also stands for a check that could not tell.
	ErrInUse = errors.New("a program uses the files of the workspace")
	// ErrUseUnknown says that the check could not tell whether a program uses the files of the workspace.
	ErrUseUnknown = errors.New("cannot see whether a program uses the files of the workspace")
	// ErrNoOwnCommits says that the workspace made no commit of its own.
	ErrNoOwnCommits = errors.New("the workspace has no commit of its own")
	// ErrNotLanded says that the target branch does not have the work yet.
	ErrNotLanded = errors.New("the work has not landed in the target branch")
	// ErrPullOpen says that a pull request from the workspace branch is open.
	ErrPullOpen = errors.New("the workspace has an open pull request")

	// ErrMerging is the ErrPending of a move that was interrupted, in a refresh or
	// in a resolve with complete. Only a refresh ends it.
	ErrMerging = fmt.Errorf("%w: a refresh was interrupted", ErrPending)
	// ErrUnpushed is the ErrPending of a refresh whose push is not confirmed.
	ErrUnpushed = fmt.Errorf("%w: the push of a refresh is not confirmed", ErrPending)

	errRetire = errors.New("cannot check the workspace")
)

// LocalError says which work or file of a workspace stops its removal.
type LocalError string

func (e LocalError) Error() string { return string(e) }

// removal is in the record of a workspace from before its first effect.
type removal struct {
	Kept []contract.Kept `json:"kept"`
	// Root is the inode of the workspace_dir of the removal. In another one,
	// what was moved is not found, which is not the same as deleted.
	Root uint64 `json:"root"`
	// Unfinished says that a publication was unresolved before the removal.
	Unfinished bool `json:"unfinished,omitzero"`
	// Delete says that the last look has passed, so only deleting is left.
	Delete bool `json:"delete,omitzero"`
	// Branch is the tip of the remote branch if it can be deleted: the work up to
	// this commit has landed. Empty: the branch stays.
	Branch string `json:"branch,omitzero"`
	// Cleanup marks a removal started by Clean, so a repeat of Clean finishes
	// it while an agent's interrupted retire stays unresolved.
	Cleanup bool `json:"cleanup,omitzero"`
}

// Guard is what only the caller of Retire can do before the removal, under the
// lock of the record.
type Guard struct {
	// Prepare resolves repository setup and remaining guard callbacks after
	// Retire holds the workspace lock and rejects busy, non-holder, and
	// unresolved-state requests. When non-nil, its returned Setup replaces the
	// caller's Setup before repository matching and removal.
	Prepare func(ctx context.Context, repository string, guard *Guard) (Setup, error)
	// Settle settles the unfinished publication of p and stores a closed record.
	// tip is the tip of its remote branch, or contract.TipAbsent. It returns an
	// error only to end the request.
	Settle func(ctx context.Context, p *Publication, tip string) error
	// Pulls returns an error unless all pull requests of the workspace were read
	// and none is open.
	Pulls func(ctx context.Context) error
	// Scan returns the secret scan for what an archive of the private clone
	// holds, or nil if the operator wants none. The programs that it starts hold
	// lock open.
	Scan func(clone string, lock *os.File) Scan
	// Used reports whether an open pull request has the remote branch as its head
	// or its base. An error says that not all of them were read.
	Used func(ctx context.Context) (bool, error)
	// Delete deletes the remote branch if it is at tip and returns where it is
	// then, or contract.TipAbsent. After an error that is not known. The programs
	// that it starts hold lock open. nil: the operator does not allow it.
	Delete func(ctx context.Context, tip string, lock *os.File) (string, error)
}

var step = func(string) {} // Tests act between two steps.

// The content of the "locked" file of Git, which makes "git worktree prune"
// keep an entry whose directory is moved.
const pruneLock = "pr-guard removes this workspace\n"

// Retire removes a workspace that no program uses. Without discard, it has no
// work of its own that is nowhere else. discard is the snapshot of the work that
// the caller gives up: Retire saves it in an archive first. A repeat finishes a
// removal that was interrupted.
//
// With ErrUncertain, the workspace can be partly removed, and kept can be
// incomplete.
func Retire(ctx context.Context, git *gitcmd.Runner, setup Setup, label, handle, discard string, guard Guard) (contract.Retired, error) {
	var none contract.Retired
	ctx, cancel := context.WithTimeout(ctx, getCreateLimit(ctx))
	defer cancel()
	restrictUmask()
	records, err := store.Open(setup.StateDir, recordKind)
	if err != nil {
		return none, unavailable(err)
	}
	defer records.Close()
	t, err := beginWrite(records, setup.Principal, label, handle)
	if err != nil {
		return none, err
	}
	defer t.lock.Close()
	removing := t.entry.Removal
	switch {
	case t.entry.holds():
		return none, ErrResolving
	case t.entry.Merge != nil:
		return none, ErrMerging
	// No request ends an unfinished preparation.
	case t.entry.Unresolved && t.entry.Publication == nil && removing == nil:
		return none, ErrPending
	}
	if guard.Prepare != nil {
		prepared, err := guard.Prepare(ctx, t.entry.Repository, &guard)
		if err != nil {
			return none, err
		}
		setup = prepared
	}
	if t.entry.Repository != setup.Remote.Alias {
		return none, ErrUnavailable
	}
	work, err := store.OpenRoot(setup.WorkspaceDir)
	if err != nil {
		return none, unavailable(errWorkspaceDir)
	}
	defer work.Close()
	dir, err := work.Stat(".")
	if err != nil {
		return none, unavailable(errWorkspaceDir)
	}
	j := &retiring{turn: t, git: git, setup: setup, work: work, handle: handle, discard: discard,
		clone: filepath.Join(setup.StateDir, "clones", t.entry.Repository+".git")}

	if removing != nil {
		if removing.Root != inode(dir) {
			return j.retired(), ErrUncertain
		}
		// A lost rename leaves the workspace at its path. Then decide again.
		if removing.Delete && j.location(handle) == "" {
			switch err := j.renew(removing.Kept); {
			case err == nil:
				if err := j.free(ctx, j.away()); err != nil {
					return none, err
				}
				return j.delete(ctx, guard)
			// The archive can still be there. The record must go on naming it.
			case !errors.Is(err, fs.ErrNotExist):
				return j.retired(), ErrUncertain
			}
		}
		// Make the workspace whole, then decide again.
		if !j.restore() {
			return none, errMoved
		}
		t.entry.Removal, t.entry.Unresolved = nil, removing.Unfinished
		if t.lock.Write(recordVersion, t.entry) != nil {
			return none, ErrUncertain
		}
	}
	return j.remove(ctx, records, dir, guard)
}

// remove runs the shared removal checks, records Removal, moves and re-checks
// the workspace under lock, writes the retired note, and deletes it.
func (j *retiring) remove(ctx context.Context, records *store.Dir, dir fs.FileInfo, guard Guard) (contract.Retired, error) {
	var none contract.Retired
	var rewritten *RewrittenError
	tip := j.cachedTip
	if tip == "" {
		var err error
		if _, tip, err = FetchTarget(ctx, j.git, j.setup.StateDir, j.setup.Remote); err != nil {
			if errors.As(err, &rewritten) {
				return none, err
			}
			return none, unavailable(err)
		}
	}
	// With discard, the record stays as it is: what Settle closes, no later
	// request would know to keep. Clean rejects unresolved writes before remove.
	if !j.requireOwn && j.entry.unresolved() && j.discard == "" {
		if err := j.unfinished(ctx, records, tip, guard); err != nil {
			return none, err
		}
	}
	if err := guard.Pulls(ctx); err != nil {
		return none, err
	}
	first, err := j.look(ctx, tip, j.handle, j.admin())
	if err != nil {
		return none, err
	}
	if err := j.free(ctx, j.handle); err != nil {
		return none, err
	}
	if j.cachedTip != "" && !j.freshTip {
		_, tip, err = FetchTarget(ctx, j.git, j.setup.StateDir, j.setup.Remote)
		switch {
		case errors.As(err, &rewritten):
			return none, err
		case err != nil:
			return none, unavailable(err)
		}
		if j.onTip != nil {
			j.onTip(tip)
		}
	}

	before := j.entry
	j.entry.Unresolved = true
	j.entry.Removal = &removal{Kept: first.kept, Root: inode(dir), Unfinished: before.Unresolved, Cleanup: j.requireOwn}
	if j.requireOwn {
		j.entry.Holder, j.entry.LeaseEnd = "", time.Time{}
		if j.lock.Write(recordVersion, j.entry) != nil {
			return none, ErrUncertain
		}
	} else if err := j.accept(); err != nil {
		return none, err
	}
	callStep(ctx, "recorded")
	last, err := j.lookAway(ctx, tip)
	branch := ""
	if err == nil {
		branch, err = j.deletable(ctx, tip, last, guard)
	}
	if err == nil && j.discard != "" {
		var scan Scan
		if guard.Scan != nil {
			scan = guard.Scan(j.clone, j.lock.File())
		}
		err = j.save(ctx, &last, scan)
	}
	// Nothing has changed while the archive was written.
	if err == nil && j.discard != "" {
		callStep(ctx, "saved")
		var again found
		if again, err = j.look(ctx, tip, j.away(), j.adminAway()); err == nil && !slices.Equal(again.commits, last.commits) {
			err = errChanged
		}
	}
	if err == nil {
		if err = j.note(last.kept); err == nil {
			callStep(ctx, "noted")
		}
	}
	if err != nil {
		if !j.restore() || j.lock.Write(recordVersion, before) != nil {
			return j.retired(), fmt.Errorf("%w: %w", ErrUncertain, err)
		}
		return none, err
	}
	j.entry.Removal.Kept, j.entry.Removal.Delete, j.entry.Removal.Branch = last.kept, true, branch
	if j.lock.Write(recordVersion, j.entry) != nil {
		return j.retired(), ErrUncertain
	}
	callStep(ctx, "proven")
	return j.delete(ctx, guard)
}

// deletable returns the tip of the remote branch if it can be deleted after the
// workspace: pr-guard created the branch, its tip has landed, kept does not need
// it and no open pull request uses it. Otherwise it returns "".
func (j *retiring) deletable(ctx context.Context, tip string, seen found, guard Guard) (string, error) {
	if guard.Delete == nil || j.pruned || !j.entry.BranchCreated || seen.remote == contract.TipAbsent ||
		slices.Contains(seen.kept, contract.Kept{Kind: contract.KeptBranch, Name: Branch(j.handle)}) {
		return "", nil
	}
	// An error leaves Unknown, which proves nothing.
	l, _ := ProveLanded(ctx, j.git, j.clone, Commits{Head: seen.remote, Start: j.entry.Base, Target: tip})
	if !l.Landed() {
		return "", nil
	}
	if used, err := guard.Used(ctx); err != nil || used {
		return "", err
	}
	return seen.remote, nil
}

// deleteBranch deletes the remote branch at the proven tip. The files are gone, maybe
// since an earlier request, so it proves again that the tip has landed. A branch that
// has moved, or whose tip is no longer proven, stays, and kept names it. An error says
// that the end is not known.
func (j *retiring) deleteBranch(ctx context.Context, guard Guard) error {
	proven := j.entry.Removal.Branch
	if proven == "" || guard.Delete == nil {
		return nil
	}
	now, err := j.fetchBranch(ctx)
	if err != nil {
		return Hide(ctx, errTip, err)
	}
	landed := false
	if now == proven {
		_, target, err := FetchTarget(ctx, j.git, j.setup.StateDir, j.setup.Remote)
		var rewritten *RewrittenError
		if err != nil && !errors.As(err, &rewritten) {
			return err
		}
		if err == nil {
			l, err := ProveLanded(ctx, j.git, j.clone, Commits{Head: proven, Start: j.entry.Base, Target: target})
			if err != nil {
				return Hide(ctx, errRetire, err)
			}
			landed = l.Landed()
		}
	}
	if landed {
		if used, err := guard.Used(ctx); err != nil || used {
			return err
		}
		if now, err = guard.Delete(ctx, proven, j.lock.File()); err != nil {
			return err
		}
	}
	if landed && now == proven || now == contract.TipAbsent {
		return nil
	}
	j.entry.Removal.Kept = append(j.entry.Removal.Kept, contract.Kept{Kind: contract.KeptBranch, Name: Branch(j.handle)})
	return j.note(j.entry.Removal.Kept)
}

// unfinished lets the caller settle an unfinished publication. One that stays
// unfinished stops the removal, and so does an unconfirmed push of a refresh,
// unless the commit is on the remote branch or in the target branch. Git can have
// lost the commit, which the fetch can bring back.
func (j *retiring) unfinished(ctx context.Context, records *store.Dir, tip string, guard Guard) error {
	remote, err := j.fetchBranch(ctx)
	if err != nil {
		return Hide(ctx, errRetire, err)
	}
	elsewhere := func(commit string) bool {
		if commit == "" {
			return false
		}
		// An error here proves nothing: the commit can be missing.
		on, err := IsAncestor(ctx, j.git, j.clone, commit, remote)
		return remote != contract.TipAbsent && err == nil && on || j.landed(ctx, commit, tip)
	}
	if j.entry.Unresolved {
		view := newView(j.setup.StateDir, j.setup.WorkspaceDir, j.setup.Principal, j.handle, j.entry)
		if err := guard.Settle(ctx, &Publication{View: view, records: records, turn: j.turn}, remote); err != nil {
			return err
		}
		if j.entry.Unresolved && !elsewhere(j.entry.Publication.Commit) {
			return ErrPending
		}
	}
	if j.entry.Unpushed != "" && !elsewhere(j.entry.Unpushed) {
		return ErrUnpushed
	}
	return nil
}

// fetchBranch returns the tip of the remote branch of the workspace, or
// contract.TipAbsent. The clone can lack this commit, so a fetch gets it and
// writes no ref.
func (j *retiring) fetchBranch(ctx context.Context) (string, error) {
	clone := gitcmd.Repo{Dir: j.clone}
	tip, _, err := j.setup.Remote.Tip(ctx, j.git, clone, Branch(j.handle), 0)
	if err != nil || tip == contract.TipAbsent {
		return tip, err
	}
	_, err = j.git.Run(ctx, gitcmd.Command{Repo: clone, Env: j.setup.Remote.Env(), Keep: j.lock.File(), Limit: getFetchLimit(ctx),
		Config: []string{"http.lowSpeedLimit=1", "http.lowSpeedTime=" + strconv.Itoa(int(getStallLimit(ctx)/time.Second))},
		Args: []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
			j.setup.Remote.URL, "refs/heads/" + Branch(j.handle)}})
	return tip, err
}

func (j *retiring) landed(ctx context.Context, commit, tip string) bool {
	// An error leaves Unknown, which proves nothing.
	l, _ := ProveLanded(ctx, j.git, j.clone, Commits{Head: commit, Start: j.entry.Base, Target: tip})
	return l == NoOwnCommits || l.Landed()
}

// renew starts the age of each archive of kept again, so that what a repeat
// names does not expire at once.
func (j *retiring) renew(kept []contract.Kept) error {
	now := time.Now()
	for _, k := range kept {
		if k.Kind != contract.KeptArchive {
			continue
		}
		if err := os.Chtimes(filepath.Join(j.setup.StateDir, "archives", k.Name+".tar"), now, now); err != nil {
			return err
		}
	}
	return nil
}

// free returns ErrInUse unless no other program uses the directory at name. A
// directory that is gone is free.
func (j *retiring) free(ctx context.Context, name string) error {
	info, err := j.work.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	count := 0
	if err == nil {
		count, err = inUse(ctx, filepath.Join(j.setup.WorkspaceDir, name), info)
	}
	switch {
	case count > 0:
		return ErrInUse
	case err != nil:
		return fmt.Errorf("%w: %w", ErrInUse, err)
	}
	return nil
}

// note writes what is kept, also if it is nothing, where it outlives the record of the workspace, for
// the operator: a client can lose the reply.
func (j *retiring) note(kept []contract.Kept) error {
	notes, err := store.Open(j.setup.StateDir, "retired")
	if err != nil {
		return unavailable(err)
	}
	defer notes.Close()
	lock, err := notes.Lock(j.handle)
	if err != nil {
		return unavailable(err)
	}
	defer lock.Close()
	if err := lock.Write(recordVersion, retiredNote{j.entry.Repository, kept}); err != nil {
		return unavailable(err)
	}
	return nil
}

type retiredNote struct {
	Repository string          `json:"repository"`
	Kept       []contract.Kept `json:"kept"`
}

// retiring is one request that removes a workspace.
type retiring struct {
	*turn
	git        *gitcmd.Runner
	setup      Setup
	work       *os.Root // workspace_dir.
	handle     string
	clone      string
	discard    string
	requireOwn bool
	pruned     bool
	cachedTip  string
	freshTip   bool
	onTip      func(string)
}

// found is what a look saw in a workspace that can be removed.
type found struct {
	kept  []contract.Kept
	state State
	// commits are those that only the workspace has, only with discard. lost are
	// the commits of the record. remote is the tip of the remote branch.
	commits, lost []string
	remote        string
}

// save archives the work of the moved workspace and names it in f.kept.
func (j *retiring) save(ctx context.Context, f *found, scan Scan) error {
	published := f.remote
	if published == contract.TipAbsent {
		published = ""
	}
	name, err := saveArchive(ctx, j.git, j.setup.StateDir, j.setup.ArchiveLimit, work{
		Repository: j.entry.Repository, Handle: j.handle, Base: j.entry.Base, State: f.state, Commits: f.commits, Published: published,
		Repo: gitcmd.Repo{Dir: j.clone, GitDir: j.adminAway(), WorkTree: filepath.Join(j.setup.WorkspaceDir, j.away())},
	}, scan)
	if err != nil {
		return err
	}
	f.kept = append(f.kept, contract.Kept{Kind: contract.KeptArchive, Name: name})
	// The caller has seen HEAD, but perhaps not this commit, so it is named.
	for _, lost := range f.lost {
		if lost != f.state.Head && slices.Contains(f.commits, lost) {
			f.kept = append(f.kept, contract.Kept{Kind: contract.KeptCommit, Name: lost})
		}
	}
	return nil
}

// No handle has a dot, so these names are of no workspace.
func (j *retiring) away() string      { return "." + j.handle + ".removing" }
func (j *retiring) admin() string     { return filepath.Join(j.clone, "worktrees", j.handle) }
func (j *retiring) adminAway() string { return j.admin() + ".removing" }

// location is "" unless name is the directory and the .git file that were made.
func (j *retiring) location(name string) string {
	entry := j.entry
	entry.Unresolved = false
	return location(j.setup.WorkspaceDir, name, entry)
}

func (j *retiring) retired() contract.Retired {
	return contract.Retired{Repository: j.entry.Repository, Handle: j.handle, Kept: j.entry.Removal.Kept}
}

// lookAway moves the workspace and its entry in the clone to other names, and
// looks again. From then on no Git in the workspace can make a commit.
func (j *retiring) lookAway(ctx context.Context, tip string) (found, error) {
	var none found
	if _, err := j.work.Lstat(j.away()); !errors.Is(err, fs.ErrNotExist) {
		return none, errMoved
	}
	if !j.hold() || j.work.Rename(j.handle, j.away()) != nil {
		return none, errMoved
	}
	if j.location(j.away()) == "" {
		// What somebody else put at the path goes back there.
		if dir, err := j.work.Lstat(j.away()); err == nil && inode(dir) != j.entry.Inode {
			if _, err := j.work.Lstat(j.handle); errors.Is(err, fs.ErrNotExist) {
				j.work.Rename(j.away(), j.handle)
			}
		}
		return none, errMoved
	}
	callStep(ctx, "moved")
	if _, err := os.Lstat(j.adminAway()); !errors.Is(err, fs.ErrNotExist) || os.Rename(j.admin(), j.adminAway()) != nil {
		return none, errMoved
	}
	callStep(ctx, "detached")
	// Before the last look, so that the look sees what a program wrote that was
	// still there. Nothing can enter through the old path now.
	if err := j.free(ctx, j.away()); err != nil {
		return none, err
	}
	seen, err := j.look(ctx, tip, j.away(), j.adminAway())
	callStep(ctx, "looked")
	return seen, err
}

// hold locks the entry in the clone. A lock that is there stays as it is.
func (j *retiring) hold() bool {
	file, err := os.OpenFile(filepath.Join(j.admin(), "locked"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.Is(err, fs.ErrExist)
	}
	_, err = file.WriteString(pruneLock)
	return errors.Join(err, file.Close()) == nil
}

// unhold removes the lock only if hold made it.
func (j *retiring) unhold() {
	file := filepath.Join(j.admin(), "locked")
	// The size bounds the read: the agent can write any file here.
	if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(pruneLock)) {
		return
	}
	if content, err := os.ReadFile(file); err == nil && string(content) == pruneLock {
		os.Remove(file)
	}
}

// restore moves back what lookAway moved. It replaces nothing and moves no
// directory that somebody else put at the other name.
func (j *retiring) restore() bool {
	if dir, err := j.work.Lstat(j.away()); err == nil && inode(dir) == j.entry.Inode {
		if _, err := j.work.Lstat(j.handle); !errors.Is(err, fs.ErrNotExist) || j.work.Rename(j.away(), j.handle) != nil {
			return false
		}
	}
	_, here := os.Lstat(j.admin())
	_, away := os.Lstat(j.adminAway())
	switch {
	case errors.Is(here, fs.ErrNotExist) && away == nil:
		if os.Rename(j.adminAway(), j.admin()) != nil {
			return false
		}
	case here != nil || !errors.Is(away, fs.ErrNotExist): // A lost or a second entry.
		return false
	}
	j.unhold()
	return true
}

func (j *retiring) checkDir(name, admin string) error {
	if j.location(name) == "" {
		return errMoved
	}
	for _, state := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer"} {
		if _, err := os.Lstat(filepath.Join(admin, state)); !errors.Is(err, fs.ErrNotExist) {
			return LocalError("a merge, rebase or pick is in progress, end it first")
		}
	}
	// Git keeps the repository of a submodule there, also after "deinit".
	if _, err := os.Lstat(filepath.Join(admin, "modules")); !errors.Is(err, fs.ErrNotExist) {
		return LocalError("the workspace has a submodule repository, which would be lost")
	}
	return nil
}

func (j *retiring) checkClean(state State) error {
	if j.discard != "" && state.Snapshot != j.discard {
		return ErrNotConfirmed
	}
	if j.discard == "" && len(state.Changes) > 0 {
		var paths []string
		for _, change := range state.Changes {
			paths = append(paths, change.Path)
		}
		return blocked("the workspace has uncommitted changes", paths)
	}
	return nil
}

func cleanLost(commits []string) []string {
	slices.Sort(commits)
	return slices.DeleteFunc(slices.Compact(commits), func(c string) bool { return c == "" })
}

// look proves that the workspace at name loses nothing, or with discard only
// what the caller has confirmed and what an archive can keep. It returns the refs
// that keep its commits which are not in the target branch.
func (j *retiring) look(ctx context.Context, tip, name, admin string) (found, error) {
	var none found
	if err := j.checkDir(name, admin); err != nil {
		return none, err
	}
	repo := gitcmd.Repo{Dir: j.clone, GitDir: admin, WorkTree: filepath.Join(j.setup.WorkspaceDir, name)}
	hide := func(err error) error { return shown(ctx, errRetire, err) }
	remote, err := j.fetchBranch(ctx)
	if err != nil {
		return none, hide(err)
	}
	// As a preview takes it, so its snapshot can be compared.
	state, err := Take(ctx, j.git, repo, remote)
	if err != nil {
		return none, hide(err)
	}
	if err := j.checkClean(state); err != nil {
		return none, err
	}
	if j.pruned && (remote != contract.TipAbsent || state.Head != j.entry.Base) {
		return none, ErrNotLanded
	}
	// A reset and an expired reflog leave only the record to name these.
	seen := found{state: state, remote: remote, lost: cleanLost(j.entry.commits())}
	if j.requireOwn && !j.pruned {
		if err := j.requireLanded(ctx, tip, remote, state.Head, seen.lost); err != nil {
			return none, err
		}
	}
	seen.kept, seen.commits, err = j.commits(ctx, repo, tip, remote, state.Head, seen.lost)
	if err != nil {
		return none, hide(err)
	}
	if err := j.ignored(ctx, repo, name); err != nil {
		return none, hide(err)
	}
	return seen, nil
}

func (j *retiring) checkHeadLanded(ctx context.Context, tip, head string, recorded []string) error {
	landing, err := ProveLanded(ctx, j.git, j.clone, Commits{Head: head, Start: j.entry.Base, Target: tip})
	if err != nil {
		return Hide(ctx, errRetire, err)
	}
	if landing == NoOwnCommits {
		return ErrNoOwnCommits
	}
	if !landing.Landed() {
		return ErrNotLanded
	}
	if landing == Ancestor && len(recorded) == 0 {
		// HEAD can also be a newer commit of the target branch that somebody
		// checked out. It looks the same as own work that landed by a fast-forward.
		out, err := j.git.Run(ctx, gitcmd.Command{Repo: gitcmd.Repo{Dir: j.clone},
			Args: []string{"rev-list", "--first-parent", tip, "^" + j.entry.Base}})
		if err != nil {
			return Hide(ctx, errRetire, err)
		}
		if slices.Contains(strings.Fields(string(out)), head) {
			return ErrNoOwnCommits
		}
	}
	return nil
}

// requireLanded verifies that head contains at least one commit of its own
// that has landed in tip, and that any remote branch commits ahead of head have
// landed as well.
func (j *retiring) requireLanded(ctx context.Context, tip, remote, head string, recorded []string) error {
	if err := j.checkHeadLanded(ctx, tip, head, recorded); err != nil {
		return err
	}
	if remote != contract.TipAbsent && remote != head {
		on, err := IsAncestor(ctx, j.git, j.clone, remote, head)
		if err != nil {
			return Hide(ctx, errRetire, err)
		}
		if !on {
			rl, err := ProveLanded(ctx, j.git, j.clone, Commits{Head: remote, Start: j.entry.Base, Target: tip})
			if err != nil {
				return Hide(ctx, errRetire, err)
			}
			if !rl.Landed() && rl != NoOwnCommits {
				return ErrNotLanded
			}
		}
	}
	return nil
}

const maxBlocked = 3 // Paths that a problem names.

func blocked(what string, paths []string) LocalError {
	text := what
	for _, path := range paths[:min(len(paths), maxBlocked)] {
		text += fmt.Sprintf(" %.100q", path)
	}
	return LocalError(text)
}

// commits looks at HEAD and at each commit that only this worktree can name, in
// a reflog or a ref of its own, and at each of lost that Git still has.
// FETCH_HEAD does not count: what it names was made elsewhere. Without
// discard, each must be in the target branch, on the remote branch of the
// workspace or in a ref of the clone. With it, the second result has those that
// are not. The first result also has the refs at an earlier commit.
func (j *retiring) commits(ctx context.Context, repo gitcmd.Repo, tip, remote, head string, lost []string) ([]contract.Kept, []string, error) {
	run := func(repo gitcmd.Repo, args ...string) ([]string, error) {
		out, err := j.git.Run(ctx, gitcmd.Command{Repo: repo, Args: args})
		// A ref name can hold a Unicode space.
		return strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' }), err
	}
	clone := gitcmd.Repo{Dir: j.clone}
	contains := func(old, new string) (bool, error) { return IsAncestor(ctx, j.git, j.clone, old, new) }
	names, err := run(repo, "for-each-ref", "--format=%(refname)", "refs/worktree", "refs/bisect", "refs/rewritten")
	if err != nil {
		return nil, nil, err
	}
	// A ref without a reflog adds nothing here.
	logged, err := run(repo, append([]string{"rev-list", "--walk-reflogs", "HEAD"}, names...)...)
	if err != nil {
		return nil, nil, err
	}
	own, err := run(repo, "for-each-ref", "--format=%(objectname)", "refs/worktree", "refs/bisect", "refs/rewritten")
	if err != nil {
		return nil, nil, err
	}
	for _, name := range []string{"ORIG_HEAD", "BISECT_HEAD"} {
		commit, err := run(repo, "rev-parse", "--verify", "--quiet", name+"^{commit}")
		switch err.(type) {
		case nil:
			own = append(own, commit...)
		case *gitcmd.ExitError: // It does not exist, or Git has lost the commit.
		default:
			return nil, nil, err
		}
	}
	for _, commit := range lost {
		switch _, err := run(clone, "cat-file", "-e", commit+"^{commit}"); err.(type) {
		case nil:
			own = append(own, commit)
		case *gitcmd.ExitError: // Git has lost it.
		default:
			return nil, nil, err
		}
	}
	kept := []contract.Kept{}
	keep := func(name string) {
		if k := (contract.Kept{Kind: contract.KeptBranch, Name: name}); !slices.Contains(kept, k) {
			kept = append(kept, k)
		}
	}
	keepRef := func(ref string) {
		// Only a full name is valid for a branch such as "-x" or "@".
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok && !strings.HasPrefix(name, "-") && name != "@" {
			ref = name
		}
		keep(ref)
	}
	// A name that is not UTF-8 cannot be reported, so it keeps nothing.
	unnamed := func(ref string) bool { return strings.HasPrefix(ref, "refs/pr-guard/") || !utf8.ValidString(ref) }
	if remote != contract.TipAbsent && !j.landed(ctx, remote, tip) {
		keep(Branch(j.handle))
	}
	// The stash is shared by the whole clone, so whose work it holds is not
	// known. It stays, and kept always names it.
	stash, err := run(clone, "for-each-ref", "--format=%(refname)", "refs/stash")
	if err != nil {
		return nil, nil, err
	}
	for _, ref := range stash {
		keep(ref)
	}
	seen := map[string]bool{}
	only, earlier := []string{}, []string{}
	for _, commit := range slices.Concat([]string{head}, logged, own) {
		// What HEAD contains is where HEAD is.
		if seen[commit] {
			continue
		}
		if commit != head {
			if found, err := contains(commit, head); err != nil {
				return nil, nil, err
			} else if found {
				continue
			}
		}
		seen[commit] = true
		// Also if commit has landed: a squash does not have the ones below it.
		below, err := run(clone, "for-each-ref", "--merged="+commit, "--no-merged="+tip, "--format=%(objectname) %(refname)")
		if err != nil {
			return nil, nil, err
		}
		earlier = append(earlier, below...)
		if j.landed(ctx, commit, tip) {
			continue
		}
		// ProveLanded does not say why it has no proof. A Git that fails is no "no".
		if _, err := contains(commit, tip); err != nil {
			return nil, nil, err
		}
		refs, err := run(clone, "for-each-ref", "--contains="+commit, "--format=%(refname)")
		if err != nil {
			return nil, nil, err
		}
		refs = slices.DeleteFunc(refs, unnamed)
		onRemote := false
		if remote != contract.TipAbsent {
			if onRemote, err = contains(commit, remote); err != nil {
				return nil, nil, err
			}
		}
		if onRemote {
			keep(Branch(j.handle))
		}
		if !onRemote && len(refs) == 0 && j.discard != "" {
			only = append(only, commit)
		} else if !onRemote && len(refs) == 0 {
			where := "this workspace"
			if commit != head {
				where += ", in its reflog, in its record or in a ref of its own"
			}
			return nil, nil, LocalError(fmt.Sprintf("the commit %s exists only in %s, to keep it run git branch NAME %[1]s", commit, where))
		}
		for _, ref := range refs {
			keepRef(ref)
		}
	}
	for _, line := range earlier {
		if commit, ref, _ := strings.Cut(line, " "); !unnamed(ref) && !j.landed(ctx, commit, tip) {
			keepRef(ref)
		}
	}
	return kept, only, ctx.Err()
}

// delete removes what lookAway has moved, then the remote branch if that is planned,
// then the saved resolutions and the record. It follows no link.
func (j *retiring) delete(ctx context.Context, guard Guard) (contract.Retired, error) {
	fail := func() (contract.Retired, error) { return j.retired(), ErrUncertain }
	switch _, err := j.work.Lstat(j.away()); {
	case err == nil:
		if !j.empty(ctx) {
			return fail()
		}
	case !errors.Is(err, fs.ErrNotExist):
		return fail()
	}
	callStep(ctx, "removed")
	if os.RemoveAll(j.adminAway()) != nil {
		return fail()
	}
	callStep(ctx, "pruned")
	if err := j.deleteBranch(ctx, guard); err != nil {
		return j.retired(), fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	if dropResolutions(ctx, j.git, gitcmd.Repo{Dir: j.clone}, j.handle) != nil || dropRecord(ctx, j.lock) != nil {
		return fail()
	}
	callStep(ctx, "gone")
	return j.retired(), nil
}

// empty removes the moved directory. The .git file goes last: it shows after a
// crash that the directory is still the one of the workspace, also if a new
// directory got its inode.
func (j *retiring) empty(ctx context.Context) bool {
	info, err := j.work.Lstat(j.away())
	if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsDir() || inode(info) != j.entry.Inode {
		return false
	}
	if perm := info.Mode().Perm(); perm&0o700 != 0o700 {
		if j.work.Chmod(j.away(), perm|0o700) != nil {
			return false
		}
	}
	dir, err := j.work.OpenRoot(j.away())
	if err != nil {
		return false
	}
	defer dir.Close()
	if info, err := dir.Stat("."); err != nil || inode(info) != j.entry.Inode {
		return false
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil || len(entries) > 0 && j.location(j.away()) == "" {
		return false
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		if makeDirsWritable(dir, entry.Name()) != nil || dir.RemoveAll(entry.Name()) != nil {
			return false
		}
		callStep(ctx, "emptying")
	}
	if err := dir.Remove(".git"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	callStep(ctx, "emptied")
	// Remove takes only an empty directory.
	return j.work.Remove(j.away()) == nil
}

// makeDirsWritable grants owner rwx on name (when it is a non-symlink
// directory) and on every non-symlink directory beneath it, without following
// symlinks or calling Chmod on them.
func makeDirsWritable(root *os.Root, name string) error {
	stack := []string{name}
	for len(stack) > 0 {
		rel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		info, err := root.Lstat(rel)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsDir() {
			continue
		}
		if perm := info.Mode().Perm(); perm&0o700 != 0o700 {
			if err := root.Chmod(rel, perm|0o700); err != nil {
				return err
			}
		}
		sub, err := root.OpenRoot(rel)
		if err != nil {
			return err
		}
		entries, err := fs.ReadDir(sub.FS(), ".")
		sub.Close()
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if t := entry.Type(); !t.IsDir() && t != 0 {
				continue
			}
			stack = append(stack, path.Join(rel, entry.Name()))
		}
	}
	return nil
}
