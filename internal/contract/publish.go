package contract

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// PublishRequest names intent, never a remote, branch or source of authority.
type PublishRequest struct {
	Version     int      `json:"-"`
	Handle      string   `json:"handle"`
	Base        string   `json:"base"`
	ExpectedTip string   `json:"expected_tip"`
	Snapshot    string   `json:"snapshot"`
	Paths       []string `json:"paths"`
}

// Publication records observed revisions. An empty remote tip means unknown.
// With an uncertain outcome, the tip can also be another commit.
type Publication struct {
	Handle      string `json:"handle"`
	Base        string `json:"base"`
	ExpectedTip string `json:"expected_tip"`
	Snapshot    string `json:"snapshot"`
	Commit      string `json:"commit"`
	RemoteTip   string `json:"remote_tip,omitempty"`
}

func (Publication) Operation() Operation { return OpPublish }

func (r *PublishRequest) parse(args json.RawMessage) problem {
	if !utf8.Valid(args) {
		return problem{reason: MalformedArguments}
	}
	var handle, base, tip, snapshot, paths json.RawMessage
	if bad := decodeFields(args, map[string]*json.RawMessage{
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
		// encoding/json substitutes the replacement rune for lone surrogates.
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
		if !ok || p.Handle != req.Handle || p.Base != req.Base || p.ExpectedTip != req.ExpectedTip || p.Snapshot != req.Snapshot ||
			!fullID.MatchString(p.Commit) || len(p.Commit) != len(req.Base) || p.Commit == req.Base || p.Commit == req.ExpectedTip {
			return false
		}
		if outcome == OK {
			return p.RemoteTip == p.Commit
		}
		return p.RemoteTip == "" || (fullID.MatchString(p.RemoteTip) && len(p.RemoteTip) == len(p.Commit))
	})
}
