package contract

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// The name of an input must differ from these, so that a problem can name either.
var publishArguments = []string{"handle", "base", "expected_tip", "snapshot", "paths"}

// PublishRequest names intent, never a remote, branch or source of authority.
type PublishRequest struct {
	Version     int      `json:"-"`
	Handle      string   `json:"handle"`
	Base        string   `json:"base"`
	ExpectedTip string   `json:"expected_tip"`
	Snapshot    string   `json:"snapshot"`
	Paths       []string `json:"paths"`
}

// Publication records observed revisions. An empty commit or remote tip means
// unknown. With an uncertain outcome, the tip can also be another commit.
type Publication struct {
	Handle      string `json:"handle"`
	Base        string `json:"base"`
	ExpectedTip string `json:"expected_tip"`
	Snapshot    string `json:"snapshot"`
	Commit      string `json:"commit,omitempty"`
	RemoteTip   string `json:"remote_tip,omitempty"`
}

func (Publication) Operation() Operation { return OpPublish }

func (r *PublishRequest) parse(args json.RawMessage) problem {
	var handle, base, tip, snapshot, paths json.RawMessage
	if bad := decodeFields(args, map[string]any{
		"handle": &handle, "base": &base, "expected_tip": &tip, "snapshot": &snapshot, "paths": &paths,
	}); bad != (problem{}) {
		return bad
	}
	switch {
	case json.Unmarshal(handle, &r.Handle) != nil || !alias.MatchString(r.Handle):
		return problem{InvalidValue, "handle"}
	case json.Unmarshal(base, &r.Base) != nil || !fullID.MatchString(r.Base):
		return problem{InvalidValue, "base"}
	case json.Unmarshal(tip, &r.ExpectedTip) != nil || !fullID.MatchString(r.ExpectedTip) || len(r.ExpectedTip) != len(r.Base):
		return problem{InvalidValue, "expected_tip"}
	case json.Unmarshal(snapshot, &r.Snapshot) != nil || !fullID.MatchString(r.Snapshot) || len(r.Snapshot) != 64:
		return problem{InvalidValue, "snapshot"}
	case json.Unmarshal(paths, &r.Paths) != nil || len(r.Paths) == 0:
		return problem{InvalidValue, "paths"}
	}
	seen := make(map[string]bool)
	for _, path := range r.Paths {
		// encoding/json substitutes the replacement rune for invalid text.
		if !validPath(path) || strings.ContainsRune(path, utf8.RuneError) || seen[path] {
			return problem{InvalidValue, "paths"}
		}
		seen[path] = true
	}
	return problem{}
}

// Publish dispatches once. Only matching local and remote evidence establishes
// success. An uncertain reply can carry evidence without authorizing a retry.
func Publish(ctx context.Context, backend func(context.Context, PublishRequest) Response, version int, args json.RawMessage) Response {
	req := PublishRequest{Version: version}
	bad := req.parse(args)
	return dispatch(ctx, backend, version, req, bad, func(outcome Outcome, data Payload) bool {
		p, ok := data.(Publication)
		if !ok || p.Handle != req.Handle || p.Base != req.Base || p.ExpectedTip != req.ExpectedTip || p.Snapshot != req.Snapshot {
			return false
		}
		isID := func(id string) bool { return fullID.MatchString(id) && len(id) == len(req.Base) }
		commit := isID(p.Commit) && p.Commit != req.Base && p.Commit != req.ExpectedTip
		if outcome == OK {
			return commit && p.RemoteTip == p.Commit
		}
		return (commit && p.RemoteTip == "") || ((commit || p.Commit == "") && isID(p.RemoteTip))
	})
}
