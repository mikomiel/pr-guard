// Package backend is the built-in backend that --config selects. The adapter
// starts it as a backend program, once for each request. It answers reads from a
// forge, it creates, lists, claims, previews, publishes, refreshes, resolves and
// retires workspaces, and it places and releases holds.
package backend

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

const maxRequest = 1 << 20 // The limit of the adapter, also for a reply.

type request struct {
	Version   int                `json:"version"`
	Session   string             `json:"session"` // The label of the connection.
	Client    string             `json:"client"`  // Untrusted self-reported client name.
	Operation contract.Operation `json:"operation"`
	Arguments jsontext.Value     `json:"arguments"`
}

// A handler returns an error only if it cannot read the request.
type handler func(context.Context, *config.Config, request) (contract.Response, error)

// The operations that the backend implements. These two maps are the only list.
var (
	reads = map[contract.Operation]handler{
		contract.Lanes:               lanes,
		contract.Status:              pullRead(status),
		contract.PublishRequirements: pullRead(requirements),
		contract.WorkflowStatus:      pullRead(workflowStatus),
		contract.CIStatus:            pullRead(ciStatus),
		contract.WaitEvent:           waitEvent,
	}
	// The MCP server offers a workspace tool only for an operation in this map.
	workspaces = map[contract.Operation]handler{
		contract.OpPrepare: prepare,
		contract.OpClaim:   claim,
		contract.OpRelease: release,
		contract.OpPreview: preview,
		contract.OpPublish: publication,
		contract.OpRefresh: refresh,
		contract.OpResolve: resolve,
		contract.OpRetire:  retire,
		// Offered only with forge.hold_label.
		contract.OpHold:        placeHold,
		contract.OpReleaseHold: releaseHold,
	}
)

var errRequest = errors.New("cannot read the request")

// The workspace operations that push, and resolve, which ends a refresh. They need a
// choice about the secret scan.
var (
	pushes = []contract.Operation{contract.OpPublish, contract.OpRefresh, contract.OpResolve}
	holds  = []contract.Operation{contract.OpHold, contract.OpReleaseHold}
)

// Workspace returns the workspace operations that the MCP server offers with
// cfg, which is nil if the file cannot be used. Those that push are left out
// while no repository has a secret_scan, and hold operations are left out
// without forge.hold_label.
func Workspace(cfg *config.Config) []contract.Operation {
	if cfg == nil || (cfg.Forge != nil && !forge.CanWrite(cfg.Forge.Kind)) {
		return nil
	}
	choice := slices.ContainsFunc(cfg.Repositories, func(r config.Repository) bool { return r.SecretScan != "" })
	hold := cfg.Forge != nil && cfg.Forge.HoldLabel != ""
	return slices.DeleteFunc(slices.Sorted(maps.Keys(workspaces)), func(op contract.Operation) bool {
		return (!choice && slices.Contains(pushes, op)) || (!hold && slices.Contains(holds, op))
	})
}

// CheckConfig accepts the absolute path of a regular file. Each backend process
// reads the file with config.Load.
func CheckConfig(path string) error {
	info, err := os.Stat(path)
	if err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() {
		return errors.New("--config needs the absolute path of a regular file")
	}
	return nil
}

// Serve answers one request of the protocol for backend programs. Without a
// configuration, every operation is refused. Its errors hold nothing from the
// request. watch gives the context that a stop of the process cancels. Serve
// calls it after it has read the request.
func Serve(cfg *config.Config, in io.Reader, out io.Writer, watch func() (context.Context, context.CancelFunc)) error {
	raw, err := io.ReadAll(io.LimitReader(in, maxRequest+1))
	var req request
	// Version 2 of encoding/json rejects repeated names and respects their case.
	if err != nil || len(raw) > maxRequest || jsonv2.Unmarshal(raw, &req) != nil {
		return errRequest
	}
	if req.Client != "" && !contract.IsClientName(req.Client) {
		req.Client = ""
	}
	ctx, stop := watch()
	defer stop()
	res := unavailable
	handle := reads[req.Operation]
	if handle == nil && (cfg == nil || cfg.Forge == nil || forge.CanWrite(cfg.Forge.Kind)) {
		handle = workspaces[req.Operation]
	}
	// Every operation that is not a read has one budget. preview has a shorter one.
	if reads[req.Operation] == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, config.WriteLimit)
		defer cancel()
	}
	if cfg != nil && req.Version == contract.Version && handle != nil {
		if res, err = handle(ctx, cfg, req); err != nil {
			return err
		}
	}
	if reads[req.Operation] != nil && errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	res.Version = req.Version
	if json.NewEncoder(out).Encode(res) != nil {
		return errors.New("output failed")
	}
	return nil
}

// lanes covers every configured repository, or only the named one. Without
// state_dir there is no workspace.
func lanes(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	var args struct {
		Repository string `json:"repository"`
		Holder     string `json:"holder"`
		Compact    bool   `json:"compact"`
	}
	if jsonv2.Unmarshal(req.Arguments, &args) != nil {
		return contract.Response{}, errRequest
	}
	list := contract.LaneList{Repositories: []string{}, Lanes: []contract.Lane{}}
	for _, repository := range cfg.Repositories {
		list.Repositories = append(list.Repositories, repository.Alias)
	}
	if cfg.StateDir != "" {
		if cfg.Principal == "" { // An empty list would hide its workspaces.
			return refuseCtx(ctx, "lanes needs principal"), nil
		}
		all, err := workspace.LanesIn(cfg.StateDir, workspaceRoots(cfg), cfg.Principal, req.Session)
		if err != nil {
			return refuseCtx(ctx, err.Error()), nil
		}
		for _, lane := range all {
			// A workspace outlives its entry in the file, and stays listed.
			if !slices.Contains(list.Repositories, lane.Repository) {
				list.Repositories = append(list.Repositories, lane.Repository)
			}
			list.Lanes = append(list.Lanes, lane)
		}
	}
	if args.Repository != "" {
		if !slices.Contains(list.Repositories, args.Repository) {
			return unknownRepository, nil
		}
		list.Repositories = []string{args.Repository}
		list.Lanes = slices.DeleteFunc(list.Lanes, func(l contract.Lane) bool { return l.Repository != args.Repository })
	}
	if args.Holder != "" {
		list.Lanes = slices.DeleteFunc(list.Lanes, func(l contract.Lane) bool { return l.Holder != args.Holder })
	}
	if args.Compact {
		for i := range list.Lanes {
			list.Lanes[i].Path = ""
		}
	}
	return contract.Response{Outcome: contract.OK, Data: list}, nil
}
