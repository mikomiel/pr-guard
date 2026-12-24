package contract

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Fixed bounds. A backend can allow less, but must then reject the value.
const (
	maxTitle = 256   // Characters.
	maxBody  = 60000 // Bytes.
)

// The name of an input must differ from these, so that a problem can name either.
var publishArguments = []string{"handle", "base", "expected_tip", "snapshot", "paths", "title", "body", "inputs"}

// PublishRequest names intent, never a remote, branch or source of authority.
// Without paths, it finishes the publication of what is already committed.
type PublishRequest struct {
	Version     int            `json:"-"`
	Handle      string         `json:"handle" jsonschema:"Handle of a workspace that you hold."`
	Base        string         `json:"base" jsonschema:"base of the preview."`
	ExpectedTip string         `json:"expected_tip" jsonschema:"tip of the preview: a full commit ID or the word absent."`
	Snapshot    string         `json:"snapshot" jsonschema:"snapshot of the preview."`
	Paths       []string       `json:"paths" jsonschema:"Exactly the paths to publish, with both names of a rename. An empty list finishes an earlier publication, without title, body and inputs."`
	Title       string         `json:"title,omitempty" jsonschema:"One line: the subject of the commit and the title of a new pull request."`
	Body        string         `json:"body,omitempty" jsonschema:"The reason for the change."`
	Inputs      map[string]any `json:"inputs,omitempty" jsonschema:"Values for the inputs of the preview, by name. Each is a string or a list of strings."`
}

// Publication records observed revisions. An empty commit or remote tip means
// unknown. With an uncertain outcome, the tip can also be another commit.
type Publication struct {
	Handle      string `json:"handle"`
	Base        string `json:"base"`
	ExpectedTip string `json:"expected_tip"`
	Snapshot    string `json:"snapshot"`
	Commit      string `json:"commit,omitempty" jsonschema:"The published commit."`
	RemoteTip   string `json:"remote_tip,omitempty" jsonschema:"Commit that the backend saw on the remote branch."`
	Repository  string `json:"repository,omitempty"` // Only with PullRequest.
	PullRequest int64  `json:"pull_request,omitempty"`
}

func (Publication) Operation() Operation { return OpPublish }

func (r *PublishRequest) parse(args json.RawMessage) problem {
	var handle, base, tip, snapshot, paths, inputs json.RawMessage
	if bad := decodeFields(args, map[string]any{
		"handle": &handle, "base": &base, "expected_tip": &tip, "snapshot": &snapshot, "paths": &paths,
		"title": &r.Title, "body": &r.Body, "inputs": &inputs,
	}, "title", "body", "inputs"); bad != (problem{}) {
		return bad
	}
	switch {
	case json.Unmarshal(handle, &r.Handle) != nil || !alias.MatchString(r.Handle):
		return problem{InvalidValue, "handle"}
	case json.Unmarshal(base, &r.Base) != nil || !fullID.MatchString(r.Base):
		return problem{InvalidValue, "base"}
	case json.Unmarshal(tip, &r.ExpectedTip) != nil || !isTip(r.ExpectedTip, r.Base):
		return problem{InvalidValue, "expected_tip"}
	case json.Unmarshal(snapshot, &r.Snapshot) != nil || !fullID.MatchString(r.Snapshot) || len(r.Snapshot) != 64:
		return problem{InvalidValue, "snapshot"}
	case json.Unmarshal(paths, &r.Paths) != nil:
		return problem{InvalidValue, "paths"}
	case r.Title != "" && (len(r.Paths) == 0 || !validLine(r.Title, maxTitle)):
		return problem{InvalidValue, "title"}
	case r.Body != "" && (len(r.Paths) == 0 || !validBody(r.Body)):
		return problem{InvalidValue, "body"}
	case inputs != nil && (len(r.Paths) == 0 || !r.parseInputs(inputs)):
		return problem{InvalidValue, "inputs"}
	case !validPaths(r.Paths):
		return problem{InvalidValue, "paths"}
	}
	return problem{}
}

// validPaths checks a list from a caller.
func validPaths(paths []string) bool {
	seen := make(map[string]bool)
	for _, path := range paths {
		// encoding/json substitutes the replacement rune for invalid text.
		if !validPath(path) || strings.ContainsRune(path, utf8.RuneError) || seen[path] {
			return false
		}
		seen[path] = true
	}
	return true
}

// validLine accepts one line that a caller writes for other people.
func validLine(line string, limit int) bool {
	return line != "" && line == strings.TrimSpace(line) && utf8.RuneCountInString(line) <= limit &&
		!strings.ContainsAny(line, "\u2028\u2029") &&
		!strings.ContainsFunc(line, func(r rune) bool { return r == utf8.RuneError || unicode.IsControl(r) })
}

// validBody rejects blank text, because a forge that trims it would clear the body.
func validBody(body string) bool {
	return strings.TrimSpace(body) != "" && len(body) <= maxBody &&
		!strings.ContainsFunc(body, func(r rune) bool {
			return r == utf8.RuneError || (unicode.IsControl(r) && r != '\n' && r != '\t')
		})
}

// parseInputs also rejects repeated names and invalid text, unlike encoding/json.
// Only the backend knows which names the preview had.
func (r *PublishRequest) parseInputs(raw json.RawMessage) bool {
	if jsonv2.Unmarshal(raw, &r.Inputs) != nil {
		return false
	}
	for name, value := range r.Inputs {
		if !isInputName(name) || !isInputValue(value) {
			return false
		}
	}
	return len(r.Inputs) >= 1 && len(r.Inputs) <= maxInputs
}

func isInputName(name string) bool {
	return alias.MatchString(name) && !slices.Contains(publishArguments, name)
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
		// Only a request without paths can find that its commit is already there.
		commit := isID(p.Commit) && p.Commit != req.Base && (p.Commit != req.ExpectedTip || len(req.Paths) == 0)
		if (p.Repository != "" || p.PullRequest != 0) &&
			(!alias.MatchString(p.Repository) || p.PullRequest < 1 || p.PullRequest > maxInteger) {
			return false
		}
		if outcome == OK {
			return commit && p.RemoteTip == p.Commit
		}
		return (commit && p.RemoteTip == "") || ((commit || p.Commit == "") && isID(p.RemoteTip))
	})
}
