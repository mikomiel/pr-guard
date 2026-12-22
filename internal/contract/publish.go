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
type Publication struct {
	Handle      string `json:"handle"`
	Base        string `json:"base"`
	ExpectedTip string `json:"expected_tip"`
	Snapshot    string `json:"snapshot"`
	Commit      string `json:"commit"`
	RemoteTip   string `json:"remote_tip,omitempty"`
}

func (Publication) Operation() Operation { return OpPublish }

func (r *PublishRequest) parse(args json.RawMessage) bool {
	var handle, base, tip, snapshot, paths json.RawMessage
	if !utf8.Valid(args) || !decodeFields(args, map[string]*json.RawMessage{
		"handle": &handle, "base": &base, "expected_tip": &tip, "snapshot": &snapshot, "paths": &paths,
	}) || json.Unmarshal(handle, &r.Handle) != nil || json.Unmarshal(base, &r.Base) != nil ||
		json.Unmarshal(tip, &r.ExpectedTip) != nil || json.Unmarshal(snapshot, &r.Snapshot) != nil ||
		json.Unmarshal(paths, &r.Paths) != nil || len(r.Paths) == 0 {
		return false
	}
	seen := make(map[string]bool)
	for _, path := range r.Paths {
		// encoding/json substitutes the replacement rune for lone surrogates.
		if !validPath(path) || strings.ContainsRune(path, utf8.RuneError) || seen[path] {
			return false
		}
		seen[path] = true
	}
	return alias.MatchString(r.Handle) && fullID.MatchString(r.Base) && fullID.MatchString(r.ExpectedTip) &&
		len(r.Base) == len(r.ExpectedTip) && len(r.Snapshot) == 64 && fullID.MatchString(r.Snapshot)
}

// Publish dispatches once. Only matching local and remote evidence establishes
// success. An uncertain reply can carry evidence without authorizing a retry.
func Publish(ctx context.Context, backend func(context.Context, PublishRequest) Response, version int, args json.RawMessage) Response {
	req := PublishRequest{Version: version}
	parsed := req.parse(args)
	return dispatch(ctx, backend, version, req, parsed, func(outcome Outcome, data Payload) bool {
		p, ok := data.(Publication)
		if !ok || p.Handle != req.Handle || p.Base != req.Base || p.ExpectedTip != req.ExpectedTip || p.Snapshot != req.Snapshot ||
			!fullID.MatchString(p.Commit) || len(p.Commit) != len(req.Base) || p.Commit == req.Base || p.Commit == req.ExpectedTip {
			return false
		}
		return p.RemoteTip == p.Commit || (outcome == Uncertain && p.RemoteTip == "")
	})
}
