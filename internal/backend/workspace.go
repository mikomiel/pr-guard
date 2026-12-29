package backend

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// Tests replace this.
var diagnostics io.Writer = os.Stderr

// refuse tells the operator why, in words that must hold no value.
func refuse(cause string) contract.Response {
	tell(cause)
	return unavailable
}

// tell writes one line for the operator, which must hold no value.
func tell(cause string) { fmt.Fprintln(diagnostics, "pr-guard: backend:", cause) }

// answer maps a result of the workspace package to the contract.
func answer(data contract.Payload, err error) contract.Response {
	return answerCtx(nil, data, err)
}

// newGit finds git. Its errors hold no path.
func newGit() (*gitcmd.Runner, error) {
	path, err := exec.LookPath("git")
	if err != nil {
		return nil, errors.New("cannot find git")
	}
	git, err := gitcmd.New(path)
	if err != nil {
		return nil, errors.New("cannot run git")
	}
	return git, nil
}

func workspaceRoots(cfg *config.Config) workspace.Roots {
	return workspace.Roots{Default: cfg.WorkspaceDir, Repos: cfg.WorkspaceDirs()}
}

func prepare(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	var args struct {
		Repository string `json:"repository"`
		Base       string `json:"base"`
	}
	if jsonv2.Unmarshal(req.Arguments, &args) != nil {
		return contract.Response{}, errRequest
	}
	if cfg.Forge == nil || cfg.StateDir == "" || !cfg.HasWorkspaceDir() || cfg.Principal == "" {
		return refuseCtx(ctx, "prepare needs [forge], state_dir, workspace_dir and principal"), nil
	}
	if req.Session == "" {
		return unavailable, nil
	}
	if args.Repository == "" {
		return contract.Response{Outcome: contract.Invalid, Reason: contract.MissingField, Field: "repository"}, nil
	}
	repository, refusal := find(cfg, args.Repository)
	if refusal != nil {
		return *refusal, nil
	}
	workDir := cfg.WorkspaceDirFor(repository.Alias)
	if workDir == "" {
		return refuseCtx(ctx, "prepare needs [forge], state_dir, workspace_dir and principal"), nil
	}
	git, err := newGit()
	if err != nil {
		return refuseCtx(ctx, err.Error()), nil
	}
	token, err := secret.Read(ctx, cfg.Forge.Token)
	if err != nil {
		return refuseCtx(ctx, "cannot read the token"), nil
	}
	setup := workspace.Setup{
		StateDir: cfg.StateDir, WorkspaceDir: workDir, Principal: cfg.Principal,
		MaxWorkspaces: repository.MaxWorkspaces,
		Remote: workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(cfg.Forge.URL, repository.Repository),
			Branch: repository.TargetBranch, Token: token},
	}
	created, err := workspace.Create(ctx, git, setup, req.Session, args.Base)
	return answerCtx(ctx, created, err), nil
}

func claim(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	var args struct {
		Handle string `json:"handle"`
	}
	if jsonv2.Unmarshal(req.Arguments, &args) != nil {
		return contract.Response{}, errRequest
	}
	if cfg.StateDir == "" || cfg.Principal == "" {
		return refuseCtx(ctx, "claim needs state_dir and principal"), nil
	}
	claimed, err := workspace.Claim(cfg.StateDir, cfg.Principal, req.Session, args.Handle)
	if err == nil && claimed.Unresolved && settleClaimed(ctx, cfg, req.Session, args.Handle) {
		claimed.Unresolved = false
	}
	return answerCtx(ctx, claimed, err), nil
}

// release has no data and is not a tool: the adapter sends it.
func release(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	if cfg.StateDir == "" || cfg.Principal == "" {
		return unavailable, nil // Nothing can be held.
	}
	return answerCtx(ctx, nil, workspace.Release(cfg.StateDir, cfg.Principal, req.Session)), nil
}
