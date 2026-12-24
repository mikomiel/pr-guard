package contract

import (
	"context"
	"encoding/json"
	"regexp"
)

// RetireRequest asks to remove a workspace. Discard is the snapshot of a preview.
// It confirms that the caller gives up the unfinished work in that snapshot.
type RetireRequest struct {
	Version int
	Handle  string
	Discard string
}

// Kinds of work that a backend keeps. A later version can add values.
const (
	KeptBranch  = "branch"  // A Git branch or another ref.
	KeptCommit  = "commit"  // A full commit ID.
	KeptArchive = "archive" // A label that the operator can find.
)

// Kept names work that still exists. The name is never a path on the host.
type Kept struct {
	Kind string `json:"kind" jsonschema:"branch, commit or archive. A new value also means work that still exists."`
	Name string `json:"name" jsonschema:"A ref, a full commit ID, or a label for the operator."`
}

// Retired lists the kept work that is not in the target branch. With an
// uncertain outcome, the list can be incomplete and the workspace can still exist.
type Retired struct {
	Repository string `json:"repository"`
	Handle     string `json:"handle"`
	Kept       []Kept `json:"kept" jsonschema:"Work of the workspace that still exists and is not in the target branch."`
}

func (Retired) Operation() Operation { return OpRetire }

var (
	label = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
	// What Git forbids in a ref, but validPath allows.
	notRef = regexp.MustCompile(`[\x00-\x20\x7f~^:?*\[\\]|\.\.|@\{|^@$|^-|(^|/)\.|\.lock(/|$)|\.$`)
)

func (k Kept) valid() bool {
	switch k.Kind {
	case KeptBranch:
		return validPath(k.Name) && isName(k.Name) && !notRef.MatchString(k.Name)
	case KeptCommit:
		return fullID.MatchString(k.Name)
	case KeptArchive:
		return label.MatchString(k.Name)
	}
	return false
}

func (r Retired) valid() bool {
	seen := make(map[Kept]bool)
	for _, k := range r.Kept {
		if seen[k] || !k.valid() {
			return false
		}
		seen[k] = true
	}
	return r.Kept != nil && alias.MatchString(r.Repository)
}

// Retire dispatches once. The backend must refuse to lose work that the caller
// did not give up.
func Retire(ctx context.Context, backend func(context.Context, RetireRequest) Response, version int, args json.RawMessage) Response {
	req := RetireRequest{Version: version}
	bad := decodeFields(args, map[string]any{"handle": &req.Handle, "discard": &req.Discard}, "discard")
	if bad == (problem{}) {
		if !alias.MatchString(req.Handle) {
			bad = problem{InvalidValue, "handle"}
		} else if req.Discard != "" && (len(req.Discard) != 64 || !fullID.MatchString(req.Discard)) {
			bad = problem{InvalidValue, "discard"}
		}
	}
	return dispatch(ctx, backend, version, req, bad, func(_ Outcome, data Payload) bool {
		r, ok := data.(Retired)
		return ok && r.Handle == req.Handle && r.valid()
	})
}
