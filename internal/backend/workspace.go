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
	"github.com/mikomiel/pr-guard/internal/store"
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
	refused := func(reason contract.Reason, field string, problem ...contract.ProblemEntry) contract.Response {
		res := contract.Response{Outcome: contract.Refused, Reason: reason, Field: field}
		if problem != nil {
			res.Problems = &problem
		}
		return res
	}
	var rewritten *workspace.RewrittenError
	switch {
	case err == nil:
		return contract.Response{Outcome: contract.OK, Data: data}
	case errors.Is(err, workspace.ErrUnresolved), errors.Is(err, workspace.ErrUncertain):
		refuse(err.Error())
		return contract.Response{Outcome: contract.Uncertain}
	case errors.As(err, &rewritten):
		return refused(contract.RequirementsNotMet, "", contract.ProblemEntry{Message: rewritten.Error() + ". The operator must deal with it."})
	case errors.Is(err, workspace.ErrStaleBase):
		return refused(contract.StaleRevision, "base")
	case errors.Is(err, workspace.ErrLimit):
		return refused(contract.RequirementsNotMet, "", contract.ProblemEntry{Field: "repository",
			Message: "The repository has as many workspaces as max_workspaces allows. Retire a workspace that is no longer needed, or ask the operator."})
	case errors.Is(err, workspace.ErrUnknown):
		return refused(contract.UnknownWorkspace, "")
	case errors.Is(err, workspace.ErrHeld):
		return refused(contract.Held, "")
	case err == store.ErrBusy: // Not the wait for a lock that ran out of time.
		return refused(contract.Busy, "")
	}
	return refuse(err.Error()) // The errors of workspace hold nothing private.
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
		return refuse("prepare needs [forge], state_dir, workspace_dir and principal"), nil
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
		return refuse("prepare needs [forge], state_dir, workspace_dir and principal"), nil
	}
	git, err := newGit()
	if err != nil {
		return refuse(err.Error()), nil
	}
	token, err := secret.Read(ctx, cfg.Forge.Token)
	if err != nil {
		return refuse("cannot read the token"), nil
	}
	setup := workspace.Setup{
		StateDir: cfg.StateDir, WorkspaceDir: workDir, Principal: cfg.Principal,
		MaxWorkspaces: repository.MaxWorkspaces,
		Remote: workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(cfg.Forge.URL, repository.Repository),
			Branch: repository.TargetBranch, Token: token},
	}
	return answer(workspace.Create(ctx, git, setup, req.Session, args.Base)), nil
}

func claim(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	var args struct {
		Handle string `json:"handle"`
	}
	if jsonv2.Unmarshal(req.Arguments, &args) != nil {
		return contract.Response{}, errRequest
	}
	if cfg.StateDir == "" || cfg.Principal == "" {
		return refuse("claim needs state_dir and principal"), nil
	}
	claimed, err := workspace.Claim(cfg.StateDir, cfg.Principal, req.Session, args.Handle)
	if err == nil && claimed.Unresolved && settleClaimed(ctx, cfg, req.Session, args.Handle) {
		claimed.Unresolved = false
	}
	return answer(claimed, err), nil
}

// release has no data and is not a tool: the adapter sends it.
func release(_ context.Context, cfg *config.Config, req request) (contract.Response, error) {
	if cfg.StateDir == "" || cfg.Principal == "" {
		return unavailable, nil // Nothing can be held.
	}
	return answer(nil, workspace.Release(cfg.StateDir, cfg.Principal, req.Session)), nil
}
