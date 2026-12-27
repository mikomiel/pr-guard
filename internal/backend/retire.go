package backend

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"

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

var (
	errPullOpen  = errors.New("the workspace has an open pull request")
	errPullsRead = errors.New("cannot read from the forge")
)

func retire(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	handle := func(ctx context.Context, r contract.RetireRequest) contract.Response {
		ctx, cancel := context.WithTimeout(ctx, config.WriteLimit)
		defer cancel()
		res := retireRequest(ctx, cfg, req.Session, r)
		res.Version = r.Version // Retire compares it with the request.
		return res
	}
	return contract.Retire(ctx, handle, req.Version, json.RawMessage(req.Arguments)), nil
}

// retireRequest writes nothing to the forge, so it needs no write token.
func retireRequest(ctx context.Context, cfg *config.Config, session string, r contract.RetireRequest) contract.Response {
	if cfg.Forge == nil || cfg.StateDir == "" || cfg.WorkspaceDir == "" || cfg.Principal == "" {
		return refuse("retire needs [forge], state_dir, workspace_dir and principal")
	}
	if session == "" {
		return unavailable
	}
	alias, err := workspace.Repository(cfg.StateDir, cfg.Principal, r.Handle)
	if err != nil {
		return answer(nil, err)
	}
	repository, missing := find(cfg, alias)
	if missing != nil {
		return refuse("the repository of the workspace is not configured")
	}
	path, err := exec.LookPath("git")
	if err != nil {
		return refuse("cannot find git")
	}
	git, err := gitcmd.New(path)
	if err != nil {
		return refuse("cannot run git")
	}
	token, err := secret.Read(ctx, cfg.Forge.Token)
	if err != nil {
		return refuse("cannot read the token")
	}
	reader, err := open.Reader(cfg.Forge.Kind, cfg.Forge.URL, token.Reveal())
	if err != nil {
		return refuse("cannot use the forge")
	}
	setup := workspace.Setup{StateDir: cfg.StateDir, WorkspaceDir: cfg.WorkspaceDir, Principal: cfg.Principal,
		Remote: workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(cfg.Forge.URL, repository.Repository),
			Branch: repository.TargetBranch, Token: token}}
	branch := workspace.Branch(r.Handle)
	guard := workspace.Guard{
		Settle: func(ctx context.Context, turn *workspace.Publication, tip string) error {
			repo, err := turn.View.Worktree()
			if err != nil {
				return err
			}
			d := publish.Delivery{Hooks: hook.Runner{Git: git, Repo: turn.View.Clone.Dir, Keep: turn.Lock()},
				Remote: setup.Remote, Branch: branch}
			_, _, _, err = settleRecord(ctx, turn, repo, d, tip, true)
			if err == nil || errors.Is(err, gitcmd.ErrIndexLocked) || errors.Is(err, errStore) {
				return err
			}
			// The publication stays unfinished, and Retire looks for a proof.
			tell("cannot settle the publication")
			return nil
		},
		Pulls: func(ctx context.Context) error {
			return noOpenPull(ctx, reader, repository.Repository, branch)
		},
	}
	got, err := workspace.Retire(ctx, git, setup, session, r.Handle, r.Discard, guard)
	return retired(got, err)
}

// noOpenPull reads the pull requests of the branch of a workspace, into every
// branch.
func noOpenPull(ctx context.Context, reader forge.Reader, repo, branch string) error {
	pulls, err := reader.Pulls(ctx, repo, branch, "")
	if err != nil {
		return errPullsRead
	}
	if found, _ := publish.Matching(pulls, "", "", 0); len(found) > 0 {
		return errPullOpen
	}
	return nil
}

// retired maps a result of workspace.Retire to the contract.
func retired(got contract.Retired, err error) contract.Response {
	var local workspace.LocalError
	switch {
	case err == nil:
		return contract.Response{Outcome: contract.OK, Data: got}
	case errors.Is(err, workspace.ErrUncertain):
		res := answer(nil, err)
		if got.Handle != "" {
			res.Data = got
		}
		return res
	case errors.Is(err, workspace.ErrNoDiscard):
		res := refusal(contract.InvalidValue, "discard", err.Error())
		res.Outcome = contract.Invalid
		return res
	case errors.Is(err, workspace.ErrNotHolder):
		return contract.Response{Outcome: contract.Refused, Reason: contract.NotHolder}
	case errors.Is(err, workspace.ErrMerging):
		return refusal(contract.Unresolved, "", "A refresh of this workspace was interrupted. Only refresh ends it.")
	case errors.Is(err, workspace.ErrPending):
		return refusal(contract.Unresolved, "", "A publication is finished by publish with empty paths. "+
			"If publish cannot, or the preparation is unfinished, ask the operator.")
	case errors.Is(err, errPullOpen):
		return contract.Response{Outcome: contract.Refused, Reason: contract.PullRequestOpen}
	case errors.Is(err, errPullsRead):
		return refuse(err.Error())
	case errors.As(err, &local):
		return refusal(contract.LocalChanges, "", local.Error())
	case errors.Is(err, workspace.ErrInUse):
		tell(err.Error())
		return refusal(contract.Busy, "", err.Error())
	case errors.Is(err, store.ErrBusy):
		return contract.Response{Outcome: contract.Refused, Reason: contract.Busy}
	}
	return refusedPreview(err)
}
