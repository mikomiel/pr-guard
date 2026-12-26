package contract

import (
	"context"
	"encoding/json"
	"regexp"
)

// PrepareRequest carries no path or identity. The backend is already bound
// to a session and must check identity and repository access itself. Without a
// base it starts from the current tip.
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

// Prepared is a new workspace. Its path is information for the client, never a
// proof or an argument.
type Prepared struct {
	Workspace
	Path string `json:"path,omitempty" jsonschema:"Absolute directory of the workspace. Absent if the backend does not say where you can reach the files."`
}

func (Prepared) Operation() Operation { return OpPrepare }

// isLocation reports whether a result can have this path of a workspace.
func isLocation(path string) bool {
	return path == "" || (path[0] == '/' && validPath(path[1:]))
}

var (
	alias  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	fullID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// IsAlias reports whether s has the form of a repository alias.
func IsAlias(s string) bool { return alias.MatchString(s) }

// IsCommit reports whether s is a full commit ID, SHA-1 or SHA-256.
func IsCommit(s string) bool { return fullID.MatchString(s) }

// Prepare is separate from Read because it changes state.
func Prepare(ctx context.Context, backend func(context.Context, PrepareRequest) Response, version int, args json.RawMessage) Response {
	req := PrepareRequest{Version: version}
	bad := decodeFields(args, map[string]any{"repository": &req.Repository, "base": &req.Base}, "base")
	if bad == (problem{}) {
		if !alias.MatchString(req.Repository) {
			bad = problem{InvalidValue, "repository"}
		} else if req.Base != "" && !fullID.MatchString(req.Base) {
			bad = problem{InvalidValue, "base"}
		}
	}
	return dispatch(ctx, backend, version, req, bad, func(outcome Outcome, data Payload) bool {
		w, ok := data.(Prepared)
		return outcome == OK && ok && w.Repository == req.Repository && (w.Base == req.Base || req.Base == "") &&
			fullID.MatchString(w.Base) && alias.MatchString(w.Handle) && isLocation(w.Path)
	})
}
