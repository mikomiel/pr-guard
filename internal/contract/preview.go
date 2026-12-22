package contract

import (
	"context"
	"encoding/json"
	"io/fs"
	"regexp"
	"strings"
)

type PreviewRequest struct {
	Version int
	Handle  string
}

// Change retains both columns of Git's short status, including spaces.
type Change struct {
	Status string `json:"status"`
	Path   string `json:"path"`
	From   string `json:"from,omitempty"`
}

type Requirement struct {
	Name     string `json:"name"`
	Evidence string `json:"evidence"`
}

// Report describes an observation, never a grant to publish.
type Report struct {
	Workspace
	Snapshot     string        `json:"snapshot"`
	Changes      []Change      `json:"changes"`
	Requirements []Requirement `json:"requirements"`
}

func (Report) Operation() Operation { return OpPreview }

// Ordinary staged/unstaged pairs, conflicts and individual untracked files.
var shortStatus = regexp.MustCompile(`^( [MTADRC]|[MTARC][ MTD]|D |DD|AU|UD|UA|DU|AA|UU|\?\?)$`)

func validPath(path string) bool {
	return path != "." && fs.ValidPath(path) && !strings.ContainsRune(path, 0)
}

func (r Report) valid() bool {
	if !alias.MatchString(r.Repository) || !fullID.MatchString(r.Base) || len(r.Snapshot) != 64 ||
		!fullID.MatchString(r.Snapshot) || r.Changes == nil || r.Requirements == nil {
		return false
	}
	for _, c := range r.Changes {
		if !validPath(c.Path) || !shortStatus.MatchString(c.Status) {
			return false
		}
		if strings.ContainsAny(c.Status, "RC") {
			if !validPath(c.From) || c.From == c.Path {
				return false
			}
		} else if c.From != "" {
			return false
		}
	}
	seen := make(map[string]bool)
	for _, req := range r.Requirements {
		if !alias.MatchString(req.Name) || seen[req.Name] ||
			(req.Evidence != "missing" && req.Evidence != "passed" && req.Evidence != "failed") {
			return false
		}
		seen[req.Name] = true
	}
	return true
}

// Preview asks a session-bound backend for current changes and evidence.
func Preview(ctx context.Context, backend func(context.Context, PreviewRequest) Response, version int, args json.RawMessage) Response {
	req := PreviewRequest{Version: version}
	bad := decodeFields(args, map[string]*string{"handle": &req.Handle})
	if bad == (problem{}) && !alias.MatchString(req.Handle) {
		bad = problem{InvalidValue, "handle"}
	}
	return dispatch(ctx, backend, version, req, bad, func(outcome Outcome, data Payload) bool {
		r, ok := data.(Report)
		return outcome == OK && ok && r.Handle == req.Handle && r.valid()
	})
}
