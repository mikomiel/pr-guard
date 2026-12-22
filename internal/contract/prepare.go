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

func (Workspace) Operation() Operation { return OpPrepare }

var (
	alias  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	fullID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// Prepare is separate from Read because it changes state.
func Prepare(ctx context.Context, backend func(context.Context, PrepareRequest) Response, version int, args json.RawMessage) Response {
	req := PrepareRequest{Version: version}
	parsed := decodeFields(args, map[string]*string{"repository": &req.Repository, "base": &req.Base}) &&
		alias.MatchString(req.Repository) && fullID.MatchString(req.Base)
	return dispatch(ctx, backend, version, req, parsed, func(outcome Outcome, data Payload) bool {
		w, ok := data.(Workspace)
		return outcome == OK && ok && w.Repository == req.Repository && w.Base == req.Base && alias.MatchString(w.Handle)
	})
}
