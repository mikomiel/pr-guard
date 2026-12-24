package contract

import (
	"context"
	"encoding/json"
)

// RefreshRequest asks to bring the target branch into a workspace. The backend
// knows that branch. The caller cannot name it.
type RefreshRequest struct {
	Version int
	Handle  string
}

// ResolveRequest ends the conflict resolution that a refresh has started.
type ResolveRequest struct {
	Version int
	Handle  string
	Step    string
	// Keep has files in conflict that stay as they are. For a conflict without
	// markers, only the caller knows whether that is intended.
	Keep []string
}

const (
	StepComplete = "complete"
	StepAbort    = "abort"
)

// States of a workspace after a refresh or a resolution. A later version can
// add values, so a client must not treat an unknown one as current.
const (
	RefreshCurrent    = "current"
	RefreshUpdated    = "updated"
	RefreshConflicted = "conflicted" // Nothing was changed.
	RefreshResolving  = "resolving"  // The files hold an unfinished merge.
	RefreshAborted    = "aborted"
)

// Refreshed is the result of both operations. Base is the commit of the target
// branch that the request was about, and Head the commit of the workspace. With
// an uncertain outcome, the state is the last one seen in the workspace, and a
// push can be unconfirmed.
type Refreshed struct {
	Repository string `json:"repository"`
	Handle     string `json:"handle"`
	Base       string `json:"base" jsonschema:"Commit of the target branch that the request was about."`
	Head       string `json:"head" jsonschema:"Commit of the workspace after the request."`
	State      string `json:"state" jsonschema:"current: the workspace already had base, and nothing was pushed. updated: it has base now or its commit was pushed, and earlier checks and reviews do not count for the new commit. conflicted: nothing was changed. Publish or undo the local changes, then refresh again. If there are none, prepare a new workspace. resolving: the files hold an unfinished merge. Edit those in paths or decide to keep them, then call resolve. aborted: as before the merge. A new value never means current."`
	// Paths are the files in conflict. While resolving, an empty list means that
	// none is left. In other states than conflicted and resolving, it is absent.
	Paths     []string `json:"paths,omitzero" jsonschema:"Files in conflict. Only with conflicted and resolving, and empty if none is left."`
	Truncated bool     `json:"truncated,omitempty" jsonschema:"The list of paths is not complete."`
}

func (Refreshed) Operation() Operation { return OpRefresh }

func (r Refreshed) valid() bool {
	switch r.State {
	case RefreshCurrent, RefreshUpdated, RefreshAborted:
		if r.Paths != nil {
			return false
		}
	case RefreshConflicted:
		if len(r.Paths) == 0 {
			return false
		}
	case RefreshResolving:
		if r.Paths == nil {
			return false
		}
	default:
		return false
	}
	seen := make(map[string]bool)
	for _, path := range r.Paths {
		if seen[path] || !validPath(path) {
			return false
		}
		seen[path] = true
	}
	return alias.MatchString(r.Repository) && fullID.MatchString(r.Base) && fullID.MatchString(r.Head) &&
		len(r.Base) == len(r.Head) && (!r.Truncated || len(r.Paths) > 0)
}

// Refresh dispatches once. A push is never forced. The caller can repeat the
// request, also while a resolution is held.
func Refresh(ctx context.Context, backend func(context.Context, RefreshRequest) Response, version int, args json.RawMessage) Response {
	handle, bad := parseHandle(args)
	return dispatch(ctx, backend, version, RefreshRequest{version, handle}, bad, func(_ Outcome, data Payload) bool {
		r, ok := data.(Refreshed)
		return ok && r.Handle == handle && r.State != RefreshAborted && r.valid()
	})
}

// Resolve dispatches once. It completes or aborts the merge that a refresh holds.
func Resolve(ctx context.Context, backend func(context.Context, ResolveRequest) Response, version int, args json.RawMessage) Response {
	req := ResolveRequest{Version: version}
	bad := decodeFields(args, map[string]any{"handle": &req.Handle, "step": &req.Step, "keep": &req.Keep}, "keep")
	if bad == (problem{}) {
		if !alias.MatchString(req.Handle) {
			bad = problem{InvalidValue, "handle"}
		} else if req.Step != StepComplete && req.Step != StepAbort {
			bad = problem{InvalidValue, "step"}
		} else if len(req.Keep) > 0 && req.Step != StepComplete || !validPaths(req.Keep) {
			bad = problem{InvalidValue, "keep"}
		}
	}
	return dispatch(ctx, backend, version, req, bad, func(outcome Outcome, data Payload) bool {
		r, ok := data.(Refreshed)
		ended := (req.Step == StepComplete && r.State == RefreshUpdated) || (req.Step == StepAbort && r.State == RefreshAborted)
		return ok && r.Handle == req.Handle && r.valid() && (ended || (outcome == Uncertain && r.State == RefreshResolving))
	})
}
