package contract

import (
	"context"
	"encoding/json"
	"regexp"
)

// PrepareRequest carries no path or identity. The backend is already bound
// to a session and must check identity and repository access itself.
type PrepareRequest struct {
	Version    int
	Repository string
	Base       string
}

type Workspace struct {
	Repository string `json:"repository"`
	Base       string `json:"base"`
	Handle     string `json:"handle"`
}

func (Workspace) Operation() Operation { return "prepare" }

var (
	alias  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	fullID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// Prepare is separate from Read. Call once and never infer failure from
// a lost or mismatched reply, even if the caller has since canceled.
func Prepare(ctx context.Context, backend func(context.Context, PrepareRequest) Response, version int, args json.RawMessage) Response {
	req := PrepareRequest{Version: version}
	if version != Version || !decodeFields(args, map[string]*string{"repository": &req.Repository, "base": &req.Base}) ||
		!alias.MatchString(req.Repository) || !fullID.MatchString(req.Base) {
		return Response{Version: version, Outcome: Invalid}
	}
	return workspaceCall(ctx, version, backend, req, func(data Payload) bool {
		w, ok := data.(Workspace)
		return ok && w.Repository == req.Repository && w.Base == req.Base && alias.MatchString(w.Handle)
	})
}

// Both workspace operations require a complete reply for the original request.
func workspaceCall[T any](ctx context.Context, version int, backend func(context.Context, T) Response, req T, valid func(Payload) bool) Response {
	if ctx.Err() != nil {
		return Response{Version: version, Outcome: Canceled}
	}
	if backend == nil {
		return Response{Version: version, Outcome: Refused}
	}
	res := backend(ctx, req)
	if res.Version == version {
		switch res.Outcome {
		case OK:
			if valid(res.Data) {
				return res
			}
		case Invalid, Refused, Canceled, Uncertain:
			if res.Data == nil {
				return res
			}
		}
	}
	return Response{Version: version, Outcome: Uncertain}
}
