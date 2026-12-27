package contract

import (
	"context"
	"encoding/json"
)

// ClaimRequest asks to make the calling connection the holder of a workspace,
// the only one that may write to it. Like every request it carries no identity:
// the backend knows the principal and the label of the connection.
type ClaimRequest struct {
	Version int
	Handle  string
}

// Claimed describes a workspace that the calling connection now holds.
type Claimed struct {
	Workspace
	LeaseSeconds int64 `json:"lease_seconds" jsonschema:"Rest of your lease. Until it ends, no other connection can claim the workspace."`
	Unresolved   bool  `json:"unresolved" jsonschema:"An earlier write has no confirmed end. Find out what it did before you write."`
	TakenOver    bool  `json:"taken_over" jsonschema:"Another connection held the workspace before. The files can contain its unfinished edits."`
}

func (Claimed) Operation() Operation { return OpClaim }

// Claim changes who holds a workspace, never files, commits or the forge. It can
// settle an unfinished publication first. The same connection can repeat it.
func Claim(ctx context.Context, backend func(context.Context, ClaimRequest) Response, version int, args json.RawMessage) Response {
	handle, bad := parseHandle(args)
	return dispatch(ctx, backend, version, ClaimRequest{version, handle}, bad, func(outcome Outcome, data Payload) bool {
		c, ok := data.(Claimed)
		return outcome == OK && ok && c.Handle == handle && alias.MatchString(c.Repository) && fullID.MatchString(c.Base) &&
			c.LeaseSeconds >= 1 && c.LeaseSeconds <= maxInteger
	})
}

// ReleaseLeasesRequest removes the label of one connection as the holder of every
// workspace, except where a write is running. Only an adapter sends it, after that
// connection has ended. It must not be a tool or a command.
type ReleaseLeasesRequest struct {
	Version int
}

// ReleaseLeases succeeds without data, also if there was nothing to release.
// The context must outlive the connection.
func ReleaseLeases(ctx context.Context, backend func(context.Context, ReleaseLeasesRequest) Response, version int) Response {
	return dispatch(ctx, backend, version, ReleaseLeasesRequest{version}, problem{}, func(outcome Outcome, data Payload) bool {
		return outcome == OK && data == nil
	})
}
