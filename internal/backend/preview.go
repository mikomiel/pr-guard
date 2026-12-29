package backend

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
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
	if cfg.StateDir == "" || !cfg.HasWorkspaceDir() || cfg.Principal == "" {
		return refuseCtx(ctx, "preview needs state_dir, workspace_dir and principal"), nil
	}
	git, err := newGit()
	if err != nil {
		return refuseCtx(ctx, err.Error()), nil
	}
	ctx, cancel := context.WithTimeout(ctx, getReadLimit(ctx))
	defer cancel()
	view, err := workspace.LookIn(cfg.StateDir, workspaceRoots(cfg), cfg.Principal, args.Handle)
	if err != nil {
		return refusedPreview(ctx, err), nil
	}
	// Without its entry the checks are not known, and none would look like no gap.
	repository, missing := find(cfg, view.Repository)
	if missing != nil {
		return refuseCtx(ctx, "the repository of the workspace is not configured"), nil
	}
	// Settling reads the remote branch already.
	tip, read, _ := settleFirst(ctx, cfg, repository, git, view)
	if !read {
		tip, _ = remoteTip(ctx, cfg, repository, git, view)
	}
	report, err := view.Report(ctx, git, tip, repository.Checks)
	if err != nil {
		return refusedPreview(ctx, err), nil
	}
	report.Inputs = reportInputs(repository.Inputs)
	res := contract.Response{Version: req.Version, Outcome: contract.OK, Data: report}
	// The adapter drops a larger reply and reports the read as uncertain.
	if reply, err := json.Marshal(res); err != nil || len(reply) >= maxRequest { // Serve adds a newline.
		return refusedPreview(ctx, errTooLarge), nil
	}
	if err := view.Renew(req.Session); err != nil {
		tellCtx(ctx, "the lease of the workspace is not renewed") // The report still holds.
	}
	return res, nil
}

func reportInputs(declared []config.Input) []contract.Input {
	if len(declared) == 0 {
		return nil
	}
	out := make([]contract.Input, len(declared))
	for i, in := range declared {
		value := in.Value
		if list, ok := value.([]string); ok {
			value = slices.Clone(list)
		}
		out[i] = contract.Input{Name: in.Name, Description: in.Description, Required: in.Required, Value: value}
	}
	return out
}

// remoteTip returns the tip of the branch of a publication, or "" if it cannot
// be read. That never means that the branch is absent. With a tip, it also
// returns the remote, with the read token.
func remoteTip(ctx context.Context, cfg *config.Config, repository config.Repository, git *gitcmd.Runner,
	view *workspace.View) (string, workspace.Remote) {
	var none workspace.Remote
	if cfg.Forge == nil {
		tellCtx(ctx, "the forge is not configured")
		return "", none
	}
	limit := getTipLimit(ctx)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	token, err := secret.Read(ctx, cfg.Forge.Token)
	if err != nil {
		tellCtx(ctx, "cannot read the token")
		return "", none
	}
	remote := workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(cfg.Forge.URL, repository.Repository),
		Branch: repository.TargetBranch, Token: token}
	tip, _, err := remote.Tip(ctx, git, view.Clone, workspace.Branch(view.Handle), limit)
	if err != nil {
		tellCtx(ctx, "cannot read the remote branch")
		return "", none
	}
	return tip, remote
}

func refusedPreview(ctx context.Context, err error) contract.Response {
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
	return answerCtx(ctx, nil, err)
}
