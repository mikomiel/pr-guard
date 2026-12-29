package main

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/open"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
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

func cleanWorkspaces(ctx context.Context, args []string) (any, contract.Outcome, error) {
	if len(args) != 3 || args[1] != "--config" || !filepath.IsAbs(args[2]) {
		return nil, contract.Invalid, errors.New("use cleanup --config FILE with an absolute path" + helpHint)
	}
	refused := func(err error) (any, contract.Outcome, error) {
		return map[string]contract.Outcome{"outcome": contract.Refused}, contract.Refused, err
	}
	cfg, err := config.Load(args[2])
	if err != nil {
		return refused(err)
	}
	if cfg.Forge == nil || !forge.CanWrite(cfg.Forge.Kind) || cfg.StateDir == "" || !cfg.HasWorkspaceDir() || cfg.Principal == "" {
		return refused(errors.New("cleanup needs [forge] with kind forgejo, state_dir, workspace_dir and principal"))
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
	for _, r := range cfg.Repositories {
		repos[r.Alias] = r
	}
	hooks := workspace.CleanHooks{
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
			r, ok := repos[alias]
			if !ok {
				return errors.New("the repository is not configured")
			}
			pulls, err := reader.Pulls(ctx, r.Repository, workspace.Branch(handle), "")
			if err != nil {
				return errors.New("cannot read pull requests from the forge")
			}
			if slices.ContainsFunc(pulls, func(p forge.Pull) bool { return p.State == contract.StateOpen }) {
				return workspace.ErrPullOpen
			}
			return nil
		},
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
