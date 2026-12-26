package backend

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"os/exec"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// For the token and the read of the remote branch, so that the rest of a report
// survives a forge that does not answer. Tests shorten it.
var tipLimit = 30 * time.Second

const errTooLarge = workspace.Refusal("the workspace has too many changes to report, ignore or remove generated files")

func preview(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	var args struct {
		Handle string `json:"handle"`
	}
	if jsonv2.Unmarshal(req.Arguments, &args) != nil {
		return contract.Response{}, errRequest
	}
	if cfg.StateDir == "" || cfg.WorkspaceDir == "" || cfg.Principal == "" {
		return refuse("preview needs state_dir, workspace_dir and principal"), nil
	}
	path, err := exec.LookPath("git")
	if err != nil {
		return refuse("cannot find git"), nil
	}
	git, err := gitcmd.New(path)
	if err != nil {
		return refuse("cannot run git"), nil
	}
	ctx, cancel := context.WithTimeout(ctx, readLimit)
	defer cancel()
	view, err := workspace.Look(cfg.StateDir, cfg.WorkspaceDir, cfg.Principal, args.Handle)
	if err != nil {
		return refusedPreview(err), nil
	}
	// Without its entry the checks are not known, and none would look like no gap.
	repository, missing := find(cfg, view.Repository)
	if missing != nil {
		return refuse("the repository of the workspace is not configured"), nil
	}
	report, err := view.Report(ctx, git, repository.TargetBranch, remoteTip(ctx, cfg, repository, git, view), repository.Checks)
	if err != nil {
		return refusedPreview(err), nil
	}
	res := contract.Response{Version: req.Version, Outcome: contract.OK, Data: report}
	// The adapter drops a larger reply and reports the read as uncertain.
	if reply, err := json.Marshal(res); err != nil || len(reply) >= maxRequest { // Serve adds a newline.
		return refusedPreview(errTooLarge), nil
	}
	if err := view.Renew(req.Session); err != nil {
		tell("the lease of the workspace is not renewed") // The report still holds.
	}
	return res, nil
}

// remoteTip returns the tip of the branch of a publication, or "" if it cannot
// be read. That never means that the branch is absent.
func remoteTip(ctx context.Context, cfg *config.Config, repository config.Repository, git *gitcmd.Runner, view *workspace.View) string {
	if cfg.Forge == nil {
		tell("the forge is not configured")
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, tipLimit)
	defer cancel()
	token, err := secret.Read(ctx, cfg.Forge.Token)
	if err != nil {
		tell("cannot read the token")
		return ""
	}
	remote := workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(cfg.Forge.URL, repository.Repository),
		Branch: repository.TargetBranch, Token: token}
	tip, _, err := remote.Tip(ctx, git, view.Clone, workspace.Branch(view.Handle), tipLimit)
	if err != nil {
		tell("cannot read the remote branch")
		return ""
	}
	return tip
}

func refusedPreview(err error) contract.Response {
	var refusal workspace.Refusal
	switch {
	case errors.As(err, &refusal):
		// The contract drops a longer message, and a quoted name can be long.
		message := []rune(refusal.Error())
		message = message[:min(len(message), 500)]
		reason := contract.RequirementsNotMet
		if errors.Is(err, gitcmd.ErrUnsafe) { // The reason of prepare for it.
			reason = contract.BackendUnavailable
		}
		return contract.Response{Outcome: contract.Refused, Reason: reason,
			Problems: &[]contract.ProblemEntry{{Message: string(message)}}}
	case errors.Is(err, workspace.ErrUnprepared):
		return contract.Response{Outcome: contract.Refused, Reason: contract.Unresolved}
	case errors.Is(err, gitcmd.ErrIndexLocked):
		return contract.Response{Outcome: contract.Refused, Reason: contract.Busy}
	}
	return answer(nil, err)
}
