package contract

import (
	"context"
	"encoding/json"
)

// Target names the pull request that matches a workspace and its published commit.
type Target struct {
	Handle      string `json:"handle"`
	Head        string `json:"head"`
	Repository  string `json:"repository"`
	PullRequest int64  `json:"pull_request"`
}

func (t Target) matches(handle, head string) bool {
	return t.Handle == handle && t.Head == head && alias.MatchString(t.Repository) &&
		t.PullRequest >= 1 && t.PullRequest <= maxInteger
}

func checkTarget(handle, head string) problem {
	switch {
	case !alias.MatchString(handle):
		return problem{InvalidValue, "handle"}
	case !fullID.MatchString(head):
		return problem{InvalidValue, "head"}
	}
	return problem{}
}

// validID reports whether a result may carry this ID. Only an uncertain one can
// leave it out.
func validID(outcome Outcome, id int64) bool {
	return id <= maxInteger && (id > 0 || (outcome == Uncertain && id == 0))
}

// HoldRequest asks for a hold on the pull request of a workspace. The backend
// determines the owner and finds the pull request. The caller cannot name either.
type HoldRequest struct {
	Version int
	Handle  string
	Head    string
	// Reason says why, for the people who read the pull request. It can be empty.
	Reason string
}

// ReleaseRequest names one hold, so that a late repeat cannot remove a newer one.
type ReleaseRequest struct {
	Version int
	Handle  string
	Head    string
	Hold    int64
}

// PlacedHold names the caller's hold. With an uncertain outcome, an absent hold
// was not seen, but can still arrive.
type PlacedHold struct {
	Target
	Hold int64 `json:"hold,omitempty" jsonschema:"ID of your hold. release_hold needs it."`
}

// Holds that remain on a pull request, as the caller sees them. A later version
// can add values, so a client must not treat an unknown one as none.
const (
	RemainingNone  = "none"
	RemainingSelf  = "self" // Also if others have holds.
	RemainingOther = "other"
)

// ReleasedHold repeats the requested hold. With an uncertain outcome, the
// remaining holds are the last ones seen, or absent.
type ReleasedHold struct {
	Target
	Hold      int64  `json:"hold"`
	Remaining string `json:"remaining,omitempty" jsonschema:"Holds that are left. none: no hold is left. self: you have another one, call hold to get its ID. other: only others have holds. A new value never means none."`
}

func (PlacedHold) Operation() Operation   { return OpHold }
func (ReleasedHold) Operation() Operation { return OpReleaseHold }

// Hold dispatches once. A hold blocks the queue and grants nothing.
func Hold(ctx context.Context, backend func(context.Context, HoldRequest) Response, version int, args json.RawMessage) Response {
	req := HoldRequest{Version: version}
	bad := decodeFields(args, map[string]any{"handle": &req.Handle, "head": &req.Head, "reason": &req.Reason}, "reason")
	if bad == (problem{}) {
		bad = checkTarget(req.Handle, req.Head)
	}
	if bad == (problem{}) && req.Reason != "" && !validLine(req.Reason, maxLine) {
		bad = problem{InvalidValue, "reason"}
	}
	return dispatch(ctx, backend, version, req, bad, func(outcome Outcome, data Payload) bool {
		h, ok := data.(PlacedHold)
		return ok && h.matches(req.Handle, req.Head) && validID(outcome, h.Hold)
	})
}

// ReleaseHold dispatches once. It removes only a hold of the caller, and does
// not approve or merge anything.
func ReleaseHold(ctx context.Context, backend func(context.Context, ReleaseRequest) Response, version int, args json.RawMessage) Response {
	req := ReleaseRequest{Version: version}
	bad := decodeFields(args, map[string]any{"handle": &req.Handle, "head": &req.Head, "hold": &req.Hold})
	if bad == (problem{}) {
		bad = checkTarget(req.Handle, req.Head)
	}
	if bad == (problem{}) && (req.Hold < 1 || req.Hold > maxInteger) {
		bad = problem{InvalidValue, "hold"}
	}
	return dispatch(ctx, backend, version, req, bad, func(outcome Outcome, data Payload) bool {
		h, ok := data.(ReleasedHold)
		if !ok || !h.matches(req.Handle, req.Head) || h.Hold != req.Hold {
			return false
		}
		switch h.Remaining {
		case RemainingNone, RemainingSelf, RemainingOther:
			return true
		}
		return outcome == Uncertain && h.Remaining == ""
	})
}
