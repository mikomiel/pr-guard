package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/open"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// cleanupReport is the JSON output of "cleanup". Empty slices are kept so the
// output always lists both arrays.
type cleanupReport struct {
	Outcome      contract.Outcome   `json:"outcome"`
	Removed      []contract.Retired `json:"removed"`
	Kept         []workspace.Kept   `json:"kept"`
	PrunedClones []string           `json:"pruned_clones,omitempty"`
}

const maxUnstartedAgeSeconds = 3650 * 24 * 60 * 60

func cleanWorkspaces(ctx context.Context, args []string) (any, contract.Outcome, error) {
	var cfgPath string
	var maxAge time.Duration
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--config":
			if cfgPath != "" || i+1 >= len(args) || !filepath.IsAbs(args[i+1]) {
				return nil, contract.Invalid, errors.New("use cleanup --config FILE [--unstarted-max-age-seconds N] with an absolute path" + helpHint)
			}
			cfgPath, i = args[i+1], i+1
		case "--unstarted-max-age-seconds":
			if maxAge > 0 || i+1 >= len(args) {
				return nil, contract.Invalid, errors.New("use --unstarted-max-age-seconds N once" + helpHint)
			}
			n, err := parseLimitFlag(args[i+1], "--unstarted-max-age-seconds", 1, maxUnstartedAgeSeconds)
			if err != nil {
				return nil, contract.Invalid, errors.New(err.Error() + helpHint)
			}
			maxAge, i = time.Duration(n)*time.Second, i+1
		default:
			return nil, contract.Invalid, errors.New("use cleanup --config FILE [--unstarted-max-age-seconds N]" + helpHint)
		}
	}
	if cfgPath == "" {
		return nil, contract.Invalid, errors.New("use cleanup --config FILE with an absolute path" + helpHint)
	}
	refused := func(err error) (any, contract.Outcome, error) {
		return map[string]contract.Outcome{"outcome": contract.Refused}, contract.Refused, err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return refused(err)
	}
	if cfg.Forge == nil || !forge.CanWrite(cfg.Forge.Kind) || cfg.StateDir == "" || !cfg.HasWorkspaceDir() || cfg.Principal == "" {
		return refused(errors.New("cleanup needs a forge that pr-guard can write to, state_dir, workspace_dir and principal"))
	}
	path, err := exec.LookPath("git")
	if err != nil {
		return refused(errors.New("cannot find git"))
	}
	git, err := gitcmd.New(path)
	if err != nil {
		return refused(errors.New("cannot run git"))
	}
	token, err := secret.Read(ctx, cfg.Forge.Token)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return map[string]contract.Outcome{"outcome": contract.Canceled}, contract.Canceled, errors.New(string(contract.Canceled))
		}
		return refused(errors.New("cannot read the token"))
	}
	reader, err := open.Reader(cfg.Forge.Kind, cfg.Forge.URL, token.Reveal())
	if err != nil {
		return refused(errors.New("cannot use the forge"))
	}
	repos := make(map[string]config.Repository, len(cfg.Repositories))
	anyDelete := false
	for _, r := range cfg.Repositories {
		repos[r.Alias] = r
		anyDelete = anyDelete || (r.DeleteLandedBranch && cfg.Forge.WriteToken != nil)
	}
	openHead := func(ctx context.Context, alias, handle string) (bool, error) {
		r, ok := repos[alias]
		if !ok {
			return false, errors.New("the repository is not configured")
		}
		pulls, err := reader.Pulls(ctx, r.Repository, workspace.Branch(handle), "")
		if err != nil {
			return false, errors.New("cannot read pull requests from the forge")
		}
		return slices.ContainsFunc(pulls, func(p forge.Pull) bool { return p.State == contract.StateOpen }), nil
	}
	var writeToken secret.Token
	var writeRead bool
	hooks := workspace.CleanHooks{
		UnstartedMaxAge: maxAge,
		Setup: func(alias string) (workspace.Setup, bool) {
			r, ok := repos[alias]
			if !ok {
				return workspace.Setup{}, false
			}
			workDir := cfg.WorkspaceDirFor(r.Alias)
			if workDir == "" {
				return workspace.Setup{}, false
			}
			return workspace.Setup{
				StateDir:     cfg.StateDir,
				WorkspaceDir: workDir,
				Principal:    cfg.Principal,
				Recreatable:  r.Recreatable,
				Remote: workspace.Remote{
					Alias:  r.Alias,
					URL:    workspace.CloneURL(cfg.Forge.URL, r.Repository),
					Branch: r.TargetBranch,
					Token:  token,
				},
			}, true
		},
		Pulls: func(ctx context.Context, alias, handle string) error {
			if open, err := openHead(ctx, alias, handle); err != nil {
				return err
			} else if open {
				return workspace.ErrPullOpen
			}
			return nil
		},
		Used: func(ctx context.Context, alias, handle string) (bool, error) {
			if open, err := openHead(ctx, alias, handle); err != nil || open {
				return open, err
			}
			bases, ok := reader.(forge.BaseReader)
			if !ok {
				return false, errors.New("cannot read pull requests from the forge")
			}
			into, err := bases.PullsInto(ctx, repos[alias].Repository, workspace.Branch(handle))
			if err != nil {
				return false, errors.New("cannot read pull requests from the forge")
			}
			return len(into) > 0, nil
		},
	}
	if anyDelete {
		hooks.CanDelete = func(alias string) bool {
			r, ok := repos[alias]
			return ok && r.DeleteLandedBranch && cfg.Forge.WriteToken != nil
		}
		hooks.Delete = func(ctx context.Context, alias, handle, tip string, lock *os.File) (string, error) {
			if !writeRead {
				write, err := secret.Read(ctx, *cfg.Forge.WriteToken)
				if err != nil {
					if errors.Is(err, context.Canceled) {
						return "", context.Canceled
					}
					return "", errors.New("cannot read the write token")
				}
				if _, err := open.Writer(cfg.Forge.Kind, cfg.Forge.URL, token.Reveal(), write.Reveal()); err != nil {
					return "", errors.New("cannot use the write token")
				}
				writeToken, writeRead = write, true
			}
			r := repos[alias]
			remote := workspace.Remote{Alias: r.Alias, URL: workspace.CloneURL(cfg.Forge.URL, r.Repository), Branch: r.TargetBranch, Token: writeToken}
			runner := hook.Runner{Git: git, Repo: filepath.Join(cfg.StateDir, "clones", r.Alias+".git"), Keep: lock}
			now, err := publish.DeleteBranch(ctx, publish.Delivery{Hooks: runner, Remote: remote, Branch: workspace.Branch(handle), Expected: tip})
			var refused workspace.Refusal
			if errors.As(err, &refused) {
				return "", nil
			}
			return now, err
		}
	}
	res, err := workspace.CleanIn(ctx, git, cfg.StateDir, workspace.Roots{Default: cfg.WorkspaceDir, Repos: cfg.WorkspaceDirs()}, cfg.Principal, hooks)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			if res.Removed != nil {
				return cleanupReport{Outcome: contract.Canceled, Removed: res.Removed, Kept: res.Kept}, contract.Canceled, errors.New(string(contract.Canceled))
			}
			return map[string]contract.Outcome{"outcome": contract.Canceled}, contract.Canceled, errors.New(string(contract.Canceled))
		}
		return refused(err)
	}
	var pruned []string
	var pruneFailed bool
	for _, r := range cfg.Repositories {
		ok, err := workspace.PruneClone(ctx, git, cfg.StateDir, r.Alias, workspace.DefaultClonePruneInterval)
		switch {
		case errors.Is(err, store.ErrBusy):
		case errors.Is(err, context.Canceled):
			return cleanupReport{Outcome: contract.Canceled, Removed: res.Removed, Kept: res.Kept, PrunedClones: pruned}, contract.Canceled, errors.New(string(contract.Canceled))
		case err != nil:
			pruneFailed = true
		case ok:
			pruned = append(pruned, r.Alias)
		}
	}
	if slices.ContainsFunc(res.Kept, func(k workspace.Kept) bool { return k.Failed }) || pruneFailed {
		msg := "some workspaces could not be checked or removed"
		if pruneFailed {
			msg = "some workspaces or repository clones could not be checked, removed or pruned"
		}
		return cleanupReport{Outcome: contract.Uncertain, Removed: res.Removed, Kept: res.Kept, PrunedClones: pruned}, contract.Uncertain, errors.New(msg)
	}
	return cleanupReport{Outcome: contract.OK, Removed: res.Removed, Kept: res.Kept, PrunedClones: pruned}, contract.OK, nil
}
