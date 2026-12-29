package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/hold"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// holdsOf are the holds of one repository, without a writer. Without the key
// forge.hold_label they hold nothing.
func holdsOf(cfg *config.Config, repository config.Repository, reader forge.Reader) hold.Holds {
	// A kind without a HistoryReader cannot have the key.
	history, _ := reader.(forge.HistoryReader)
	return hold.Holds{Reader: history, StateDir: cfg.StateDir, Repository: repository.Repository, Label: cfg.Forge.HoldLabel}
}

func placeHold(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	handle := func(ctx context.Context, r contract.HoldRequest) contract.Response {
		ctx, cancel := context.WithTimeout(ctx, config.WriteLimit)
		defer cancel()
		res := changeHold(ctx, cfg, req.Session, r.Handle, r.Head,
			func(holds hold.Holds, target contract.Target, scan func(string) *contract.Response) contract.Response {
				var unscanned *contract.Response
				req := hold.Request{Owner: cfg.Principal, PullRequest: target.PullRequest, Reason: r.Reason}
				if r.Reason != "" {
					req.Scan = func() error {
						if unscanned = scan(r.Reason); unscanned != nil {
							return errors.New("the reason is not scanned")
						}
						return nil
					}
				}
				id, err := holds.Place(ctx, req)
				data := contract.PlacedHold{Target: target, Hold: id}
				switch {
				case unscanned != nil:
					return *unscanned
				case err == nil:
					return contract.Response{Outcome: contract.OK, Data: data}
				case errors.Is(err, hold.ErrUncertain):
					tellCtx(ctx, err.Error())
					return contract.Response{Outcome: contract.Uncertain, Data: data}
				}
				return holdRefused(ctx, err)
			})
		res.Version = r.Version // Hold compares it with the request.
		return res
	}
	return contract.Hold(ctx, handle, req.Version, json.RawMessage(req.Arguments)), nil
}

func releaseHold(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	handle := func(ctx context.Context, r contract.ReleaseRequest) contract.Response {
		ctx, cancel := context.WithTimeout(ctx, config.WriteLimit)
		defer cancel()
		res := changeHold(ctx, cfg, req.Session, r.Handle, r.Head,
			func(holds hold.Holds, target contract.Target, _ func(string) *contract.Response) contract.Response {
				remaining, err := holds.Release(ctx, hold.Request{Owner: cfg.Principal, PullRequest: target.PullRequest, Hold: r.Hold})
				data := contract.ReleasedHold{Target: target, Hold: r.Hold, Remaining: remaining}
				switch {
				case err == nil:
					return contract.Response{Outcome: contract.OK, Data: data}
				case errors.Is(err, hold.ErrUncertain):
					tellCtx(ctx, err.Error())
					return contract.Response{Outcome: contract.Uncertain, Data: data}
				}
				return holdRefused(ctx, err)
			})
		res.Version = r.Version
		return res
	}
	return contract.ReleaseHold(ctx, handle, req.Version, json.RawMessage(req.Arguments)), nil
}

// holdRefused is for an error of Place or Release without an effect that is not
// reported.
func holdRefused(ctx context.Context, err error) contract.Response {
	var missing forge.MissingLabel
	switch {
	case errors.Is(err, hold.ErrNotFound):
		return contract.Response{Outcome: contract.Refused, Reason: contract.NotFound, Field: "hold"}
	case errors.Is(err, store.ErrBusy):
		return contract.Response{Outcome: contract.Refused, Reason: contract.Busy}
	case errors.As(err, &missing): // The name is from the configuration.
		return refusal(contract.BackendUnavailable, "",
			fmt.Sprintf("The repository has no label %q. The operator must create it.", missing.Name))
	}
	tellCtx(ctx, err.Error())
	// The errors of hold, store and forge hold no path, token or server text.
	return refusal(contract.BackendUnavailable, "", err.Error())
}

// changeHold checks what both writes need, finds the open pull request of the
// workspace at head and calls change under the lock of the workspace. scan runs
// the secret scan on a reason, and returns nil or the reply that refuses it.
func changeHold(ctx context.Context, cfg *config.Config, session, handle, head string,
	change func(hold.Holds, contract.Target, func(string) *contract.Response) contract.Response) contract.Response {
	if cfg.Forge == nil || cfg.Forge.HoldLabel == "" || cfg.StateDir == "" || !cfg.HasWorkspaceDir() || cfg.Principal == "" {
		return refuseCtx(ctx, "a hold needs [forge] with hold_label, state_dir, workspace_dir and principal")
	}
	if cfg.Forge.WriteToken == nil {
		return refuseCtx(ctx, "a hold needs forge.write_token")
	}
	turn, err := workspace.BeginForgeWriteIn(cfg.StateDir, workspaceRoots(cfg), cfg.Principal, session, handle)
	if err != nil {
		return refusedWrite(ctx, err)
	}
	defer turn.Close()
	view := turn.View
	repository, missing := find(cfg, view.Repository)
	if missing != nil {
		return refuseCtx(ctx, "the repository of the workspace is not configured")
	}
	git, err := newGit()
	if err != nil {
		return refuseCtx(ctx, err.Error())
	}
	reader, token, err := connect(ctx, cfg)
	if err != nil {
		return refuseCtx(ctx, "cannot read the token or use the forge")
	}
	remote := workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(cfg.Forge.URL, repository.Repository),
		Branch: repository.TargetBranch, Token: token}
	branch := workspace.Branch(view.Handle)
	tip, _, err := remote.Tip(ctx, git, view.Clone, branch, config.ReadLimit)
	switch {
	case err != nil:
		return refuseCtx(ctx, "cannot read the remote branch")
	case tip != head:
		return stale("head")
	}
	pulls, err := reader.Pulls(ctx, repository.Repository, branch, repository.TargetBranch)
	if err != nil {
		return refuseCtx(ctx, "cannot read from the forge")
	}
	found, closed := publish.Matching(pulls, head, head, 0)
	switch {
	case len(found) > 1:
		return ambiguous()
	case len(found) == 1 && found[0].Head != head: // The forge can be behind.
		return stale("head")
	case len(found) == 0 && closed:
		return closedPull()
	case len(found) == 0:
		return contract.Response{Outcome: contract.Refused, Reason: contract.NotFound, Field: "handle"}
	}
	writer, _, err := openWriter(ctx, cfg, token)
	if err != nil {
		return refuseCtx(ctx, err.Error())
	}
	holds := holdsOf(cfg, repository, reader)
	holds.Writer = writer
	scan := func(reason string) *contract.Response { // It is posted on the pull request.
		var res contract.Response
		_, _, err := hook.Configured(cfg.Checks, repository)
		switch {
		case errors.Is(err, hook.ErrNoScanChoice):
			res = refusal(contract.BackendUnavailable, "",
				"The repository "+repository.Alias+" has no secret_scan. Ask the operator, or leave reason out.")
		case err != nil:
			res = refuseCtx(ctx, err.Error())
		default:
			runner := hook.Runner{Git: git, Repo: view.Clone.Dir, Dir: filepath.Join(cfg.StateDir, "checks"),
				Stderr: getDiagnostics(ctx), Keep: turn.Lock()}
			err = publish.ScanTexts(ctx, runner, cfg.Checks, repository, publish.Texts{Reason: reason})
			if err == nil {
				return nil
			}
			res = notSent(ctx, err)
		}
		return &res
	}
	target := contract.Target{Handle: handle, Head: head, Repository: repository.Alias, PullRequest: found[0].Number}
	res := change(holds, target, scan)
	if (res.Outcome == contract.OK || res.Outcome == contract.Uncertain) && turn.Accept() != nil {
		tellCtx(ctx, "the lease of the workspace is not renewed")
	}
	return res
}
