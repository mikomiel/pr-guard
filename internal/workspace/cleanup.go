package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

// Kept describes one workspace that Clean left in place and why.
type Kept struct {
	Handle     string `json:"handle"`
	Repository string `json:"repository,omitempty"`
	Reason     string `json:"reason"`
	Failed     bool   `json:"failed,omitempty"`
}

// CleanResult lists every workspace removed and kept by Clean.
type CleanResult struct {
	Removed []contract.Retired `json:"removed"`
	Kept    []Kept             `json:"kept"`
}

// CleanHooks supplies repository configuration and forge pull-request checks to
// Clean.
type CleanHooks struct {
	Setup           func(alias string) (Setup, bool)
	Pulls           func(ctx context.Context, repository, handle string) error
	Used            func(ctx context.Context, repository, handle string) (bool, error)
	Delete          func(ctx context.Context, repository, handle, tip string, lock *os.File) (string, error)
	CanDelete       func(repository string) bool
	UnstartedMaxAge time.Duration
}

const errCleanupIncomplete = "the removal did not finish cleanly; run cleanup again"

// Clean removes every workspace of principal whose work is proven landed in its
// target branch, using the same removal route as Retire. Workspaces that cannot
// be proven safe to remove stay and are returned with their reasons. Only a
// cancellation of ctx or an unreadable state or workspace root stops the sweep.
func Clean(ctx context.Context, git *gitcmd.Runner, stateDir, workspaceDir, principal string, hooks CleanHooks) (CleanResult, error) {
	return CleanIn(ctx, git, stateDir, Roots{Default: workspaceDir}, principal, hooks)
}

type cleanRoot struct {
	work *os.Root
	info fs.FileInfo
}

// CleanIn is like Clean using per-repository workspace roots.
func CleanIn(ctx context.Context, git *gitcmd.Runner, stateDir string, roots Roots, principal string, hooks CleanHooks) (CleanResult, error) {
	res := CleanResult{Removed: []contract.Retired{}, Kept: []Kept{}}
	if !contract.IsAlias(principal) {
		return res, ErrUnavailable
	}
	if !roots.Any() {
		return res, unavailable(errWorkspaceDir)
	}
	restrictUmask()
	records, err := store.Open(stateDir, recordKind)
	if err != nil {
		return res, unavailable(err)
	}
	defer records.Close()
	opened := map[string]cleanRoot{}
	defer func() {
		for _, cr := range opened {
			cr.work.Close()
		}
	}()
	for _, dir := range roots.uniqueDirs() {
		work, err := openWorkspaceRoot(dir)
		if err != nil {
			return res, err
		}
		if work == nil {
			continue
		}
		info, err := work.Stat(".")
		if err != nil {
			work.Close()
			return res, unavailable(errWorkspaceDir)
		}
		opened[dir] = cleanRoot{work: work, info: info}
	}
	openCleanRoot := func(dir string) (cleanRoot, error) {
		if cr, ok := opened[dir]; ok {
			return cr, nil
		}
		work, err := store.OpenRoot(dir)
		if err != nil {
			return cleanRoot{}, unavailable(errWorkspaceDir)
		}
		info, err := work.Stat(".")
		if err != nil {
			work.Close()
			return cleanRoot{}, unavailable(errWorkspaceDir)
		}
		cr := cleanRoot{work: work, info: info}
		opened[dir] = cr
		return cr, nil
	}
	if roots.Default != "" {
		if _, err := openCleanRoot(roots.Default); err != nil {
			return res, err
		}
	}
	names, err := records.Names()
	if err != nil {
		return res, unavailable(err)
	}
	tips := map[string]string{}
	for _, handle := range names {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		removed, kept, gone, err := cleanOne(ctx, git, records, roots, openCleanRoot, tips, stateDir, principal, handle, hooks)
		switch {
		case err != nil:
			return res, err
		case gone:
			continue
		case removed != nil:
			res.Removed = append(res.Removed, *removed)
		case kept != nil:
			res.Kept = append(res.Kept, *kept)
		}
	}
	return res, nil
}

func makeCleanGuard(repo, handle string, hooks CleanHooks) Guard {
	g := Guard{Pulls: func(ctx context.Context) error { return hooks.Pulls(ctx, repo, handle) }}
	if hooks.Used != nil {
		g.Used = func(ctx context.Context) (bool, error) { return hooks.Used(ctx, repo, handle) }
	}
	if hooks.Delete != nil && (hooks.CanDelete == nil || hooks.CanDelete(repo)) {
		g.Delete = func(ctx context.Context, tip string, lock *os.File) (string, error) {
			return hooks.Delete(ctx, repo, handle, tip, lock)
		}
	}
	return g
}

func cleanOne(ctx context.Context, git *gitcmd.Runner, records *store.Dir, roots Roots,
	openCleanRoot func(string) (cleanRoot, error), tips map[string]string, stateDir, principal, handle string, hooks CleanHooks) (*contract.Retired, *Kept, bool, error) {
	keep := func(repo, reason string, failed bool) (*contract.Retired, *Kept, bool, error) {
		return nil, &Kept{Handle: handle, Repository: repo, Reason: reason, Failed: failed}, false, nil
	}
	keepErr := func(repo string, err error) (*contract.Retired, *Kept, bool, error) {
		if ctx.Err() != nil && !errors.Is(err, ErrUncertain) {
			return nil, nil, false, ctx.Err()
		}
		var local LocalError
		switch {
		case errors.Is(err, ErrUncertain):
			return keep(repo, errCleanupIncomplete, true)
		case errors.Is(err, ErrPullOpen), errors.Is(err, ErrNoOwnCommits), errors.Is(err, ErrNotLanded):
			return keep(repo, err.Error(), false)
		case errors.As(err, &local):
			return keep(repo, local.Error(), false)
		case errors.Is(err, gitcmd.ErrIndexLocked):
			return keep(repo, "the Git index is locked", false)
		case err == ErrInUse:
			return keep(repo, ErrInUse.Error(), false)
		case errors.Is(err, ErrInUse):
			return keep(repo, errUseUnknown.Error(), true)
		default:
			return keep(repo, err.Error(), true)
		}
	}
	entry, err := load(records, handle)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil, true, nil
	case err != nil:
		// Never lock or rewrite a record that cannot be read.
		return keep("", "cannot read the workspace record", true)
	case entry.Principal != principal:
		return keep(entry.Repository, "belongs to another principal", false)
	}

	lock, err := lockShortly(records, handle)
	switch {
	case errors.Is(err, store.ErrBusy):
		return keep(entry.Repository, "a write or program holds the lock of the workspace", false)
	case err != nil:
		return keep(entry.Repository, "cannot lock the workspace", true)
	}
	defer lock.Close()

	// Re-read the record under its lock before deciding.
	entry, err = load(records, handle)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil, true, nil
	case err != nil:
		return keep("", "cannot read the workspace record", true)
	case entry.Principal != principal:
		return keep(entry.Repository, "belongs to another principal", false)
	}

	dir := roots.Dir(entry.Repository)
	if dir == "" {
		return keep(entry.Repository, "no workspace_dir configured for repository", true)
	}
	cr, err := openCleanRoot(dir)
	if err != nil {
		return nil, nil, false, err
	}
	work, dirInfo, workspaceDir := cr.work, cr.info, dir

	now := time.Now()
	if entry.cut(now) && lock.Write(recordVersion, entry) != nil {
		return keep(entry.Repository, "cannot update the workspace record", true)
	}
	live := entry.Holder != "" && entry.LeaseEnd.After(now)

	wctx, cancel := context.WithTimeout(ctx, getCreateLimit(ctx))
	defer cancel()

	// Finish an interrupted removal started by an earlier cleanup run.
	if entry.Removal != nil && entry.Removal.Cleanup {
		setup, ok := hooks.Setup(entry.Repository)
		if !ok {
			setup = Setup{}
		}
		setup.StateDir, setup.WorkspaceDir, setup.Principal = stateDir, workspaceDir, principal
		j := &retiring{
			turn:       &turn{lock, entry},
			git:        git,
			setup:      setup,
			work:       work,
			handle:     handle,
			clone:      filepath.Join(stateDir, "clones", entry.Repository+".git"),
			requireOwn: true,
		}
		if entry.Removal.Delete && entry.Removal.Root != inode(dirInfo) {
			return keep(entry.Repository, errCleanupIncomplete, true)
		}
		// Deletion is already committed and the workspace is moved away, so a
		// lease claimed in between does not stop cleanup from finishing it.
		if entry.Removal.Delete && j.location(handle) == "" {
			if err := j.free(wctx, j.away()); err != nil {
				if ctx.Err() != nil {
					return nil, nil, false, ctx.Err()
				}
				if err == ErrInUse {
					return keep(entry.Repository, "a program uses the files of the workspace; run cleanup again", true)
				}
				return keep(entry.Repository, errUseUnknown.Error(), true)
			}
			guard := Guard{}
			if ok {
				guard = makeCleanGuard(entry.Repository, handle, hooks)
			}
			retired, err := j.delete(wctx, guard)
			if err != nil {
				return keep(entry.Repository, errCleanupIncomplete, true)
			}
			return &retired, nil, false, nil
		}
		if live {
			return keep(entry.Repository, "a connection holds a live lease", false)
		}
		if entry.Removal.Root != inode(dirInfo) {
			return keep(entry.Repository, errCleanupIncomplete, true)
		}
		if !j.restore() {
			return keep(entry.Repository, errMoved.Error(), true)
		}
		entry.Removal, entry.Unresolved = nil, entry.Removal.Unfinished
		if lock.Write(recordVersion, entry) != nil {
			return keep(entry.Repository, errCleanupIncomplete, true)
		}
	}
	if live {
		return keep(entry.Repository, "a connection holds a live lease", false)
	}

	switch {
	case entry.holds():
		return keep(entry.Repository, "a merge with conflicts is held", false)
	case entry.Merge != nil:
		return keep(entry.Repository, "a refresh was interrupted", false)
	case entry.Unpushed != "":
		return keep(entry.Repository, "the push of a refresh is not confirmed", false)
	case entry.Removal != nil:
		return keep(entry.Repository, "an earlier retire is unresolved", false)
	case entry.Unresolved && entry.Publication == nil:
		return keep(entry.Repository, "an earlier prepare is unresolved", false)
	case entry.Unresolved:
		return keep(entry.Repository, "an earlier publish is unresolved", false)
	}

	setup, ok := hooks.Setup(entry.Repository)
	if !ok {
		return keep(entry.Repository, "the repository is not configured", true)
	}
	setup.StateDir, setup.WorkspaceDir, setup.Principal = stateDir, workspaceDir, principal

	j := &retiring{
		turn:       &turn{lock, entry},
		git:        git,
		setup:      setup,
		work:       work,
		handle:     handle,
		clone:      filepath.Join(stateDir, "clones", entry.Repository+".git"),
		requireOwn: true,
		onTip:      func(t string) { tips[entry.Repository] = t },
	}
	if err := j.checkDir(handle, j.admin()); err != nil {
		return keepErr(entry.Repository, err)
	}
	if err := j.free(wctx, handle); err != nil {
		return keepErr(entry.Repository, err)
	}
	repo := gitcmd.Repo{Dir: j.clone, GitDir: j.admin(), WorkTree: filepath.Join(workspaceDir, handle)}
	state, err := Take(wctx, git, repo, "")
	if err != nil {
		return keepErr(entry.Repository, shown(wctx, errRetire, err))
	}
	if err := j.checkClean(state); err != nil {
		return keepErr(entry.Repository, err)
	}
	if state.Head == entry.Base {
		if hooks.UnstartedMaxAge <= 0 || len(cleanLost(entry.commits())) > 0 || entry.BranchCreated || entry.PullRequest != 0 ||
			entry.Created.IsZero() || entry.Created.After(now) || now.Sub(entry.Created) < hooks.UnstartedMaxAge {
			return keep(entry.Repository, ErrNoOwnCommits.Error(), false)
		}
		j.pruned = true
	}
	if err := j.ignored(wctx, repo, handle); err != nil {
		return keepErr(entry.Repository, shown(wctx, errRetire, err))
	}
	tip, hadCache := tips[entry.Repository]
	if !hadCache {
		if _, tip, err = FetchTarget(wctx, git, stateDir, setup.Remote); err != nil {
			var rewritten *RewrittenError
			if !errors.As(err, &rewritten) {
				err = unavailable(err)
			}
			return keepErr(entry.Repository, err)
		}
		tips[entry.Repository] = tip
	}
	if !j.pruned {
		if err := j.checkHeadLanded(wctx, tip, state.Head, cleanLost(entry.commits())); err != nil {
			return keepErr(entry.Repository, err)
		}
	}
	j.cachedTip, j.freshTip = tip, !hadCache
	retired, err := j.remove(wctx, records, dirInfo, makeCleanGuard(entry.Repository, handle, hooks))
	if err == nil {
		return &retired, nil, false, nil
	}
	return keepErr(entry.Repository, err)
}
