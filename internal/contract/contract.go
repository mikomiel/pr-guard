// Package contract defines versioned requests and backend results.
package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"slices"
)

const Version = 1

// Fixed bounds. A backend with smaller limits must reject a value, not change it.
const (
	maxInteger   = 1<<53 - 1 // Exact in every JSON client.
	maxTimeoutMS = 2 * 60 * 60 * 1000
)

// Input schema limits mirror the bounds enforced by the contract.
const (
	MaxInteger   = maxInteger
	MaxTimeoutMS = maxTimeoutMS
)

type Operation string

const (
	Status              Operation = "status"
	Lanes               Operation = "lanes"
	PublishRequirements Operation = "publish_requirements"
	WorkflowStatus      Operation = "workflow_status"
	CIStatus            Operation = "ci_status"
	WaitEvent           Operation = "wait_event"

	// Workspace operations. Read does not accept them.
	OpPrepare     Operation = "prepare"
	OpPreview     Operation = "preview"
	OpPublish     Operation = "publish"
	OpHold        Operation = "hold"
	OpReleaseHold Operation = "release_hold"
	OpRefresh     Operation = "refresh"
	OpResolve     Operation = "resolve"
	OpRetire      Operation = "retire"
	OpClaim       Operation = "claim"
	OpRelease     Operation = "release"
)

// Request contains only validated arguments for the selected operation. An empty
// repository means that the caller named none. Lanes then covers every visible
// repository. Another read needs a name unless exactly one is visible: the
// backend must report the field as missing, never choose.
type Request struct {
	Version         int
	Operation       Operation
	Repository      string
	PullRequest     int64
	After           int64
	TimeoutMS       int
	Until           string // Empty or UntilSettled.
	Compact         bool
	IncludeExcerpts *bool
	Holder          string
}

type Outcome string

const (
	OK        Outcome = "ok"
	Invalid   Outcome = "invalid_request"
	Refused   Outcome = "refused"
	Canceled  Outcome = "canceled"
	Uncertain Outcome = "uncertain"
)

// Payload is a structured observation for one operation. Return a struct value.
type Payload interface {
	Operation() Operation
}

// Response has a Reason and Problems only if invalid or refused, and a Field only
// if the reason is about one known argument.
type Response struct {
	Version  int             `json:"version"`
	Outcome  Outcome         `json:"outcome"`
	Reason   Reason          `json:"reason,omitempty"`
	Field    string          `json:"field,omitempty"`
	Problems *[]ProblemEntry `json:"problems,omitempty"` // A pointer, so that == can compare responses.
	Data     Payload         `json:"data,omitempty"`
	mismatch *func()         // A pointer for the same reason.
}

// OnMismatch sets what an operation calls if a backend returns this response
// and it does not fit the request. The client learns only that it is uncertain.
func (r *Response) OnMismatch(report func()) { r.mismatch = &report }

type Backend func(context.Context, Request) Response

// Read validates the caller's version and arguments before invoking a backend once.
func Read(ctx context.Context, backend Backend, version int, op Operation, args json.RawMessage) Response {
	req := Request{Version: version, Operation: op}
	bad := req.parse(args)
	res := dispatch(ctx, backend, version, req, bad, func(outcome Outcome, data Payload) bool {
		return outcome == OK && req.matches(data)
	})
	if res.Outcome == OK {
		res.Data = req.project(res.Data)
	}
	return res
}

// dispatch is the only path to a backend. It calls at most once and never
// infers failure from a lost or mismatched reply, even if the caller has since
// canceled. Only an ok or uncertain reply can carry data, and only if accept
// ties that data to this request.
func dispatch[T any](ctx context.Context, backend func(context.Context, T) Response, version int, req T, bad problem, accept func(Outcome, Payload) bool) Response {
	if version != Version {
		bad = problem{reason: UnsupportedVersion}
	}
	if bad != (problem{}) {
		return rejection(version, Invalid, bad)
	}
	if ctx.Err() != nil {
		return Response{Version: version, Outcome: Canceled}
	}
	if backend == nil {
		return rejection(version, Refused, problem{reason: BackendUnavailable})
	}
	res := backend(ctx, req)
	if res.Version == version {
		switch res.Outcome {
		case OK, Uncertain:
			if accept(res.Outcome, res.Data) {
				return Response{Version: version, Outcome: res.Outcome, Data: res.Data}
			}
		case Invalid, Refused, Canceled:
			if res.Data == nil {
				out := rejection(version, res.Outcome, problem{res.Reason, res.Field})
				if out.Outcome != Canceled {
					_, inputs := any(req).(PublishRequest)
					out.Problems = entries(res.Problems, inputs)
				}
				return out
			}
		}
	}
	// A mismatched or malformed reply cannot establish what happened.
	// Uncertain without data is the backend's own report, not a mismatch.
	if res.mismatch != nil && (res.Version != version || res.Outcome != Uncertain || res.Data != nil) {
		(*res.mismatch)()
	}
	return Response{Version: version, Outcome: Uncertain}
}

func (r *Request) parse(args json.RawMessage) problem {
	fields := map[string]any{"repository": &r.Repository}
	switch r.Operation {
	case Lanes:
		fields["holder"] = &r.Holder
		fields["compact"] = &r.Compact
	case Status, PublishRequirements, WorkflowStatus, CIStatus, WaitEvent:
		fields["pull_request"] = &r.PullRequest
		if r.Operation == CIStatus {
			fields["compact"] = &r.Compact
			fields["include_excerpts"] = &r.IncludeExcerpts
		}
		if r.Operation == WaitEvent {
			fields["after"] = &r.After
			fields["timeout_ms"] = &r.TimeoutMS
			fields["until"] = &r.Until
		}
	default:
		return problem{reason: UnknownOperation}
	}

	if bad := decodeFields(args, fields, "repository", "until", "holder", "compact", "include_excerpts"); bad != (problem{}) {
		return bad
	}
	switch {
	case r.Repository != "" && !alias.MatchString(r.Repository):
		return problem{InvalidValue, "repository"}
	case r.Operation == Lanes && r.Holder != "" && !slices.Contains(holders, r.Holder):
		return problem{InvalidValue, "holder"}
	case r.Operation != Lanes && (r.PullRequest < 1 || r.PullRequest > maxInteger):
		return problem{InvalidValue, "pull_request"}
	case r.Operation == WaitEvent && (r.After < 0 || r.After > maxInteger):
		return problem{InvalidValue, "after"}
	case r.Operation == WaitEvent && (r.TimeoutMS < 1 || r.TimeoutMS > maxTimeoutMS):
		return problem{InvalidValue, "timeout_ms"}
	case r.Until != "" && r.Until != UntilSettled:
		return problem{InvalidValue, "until"}
	}
	return problem{}
}

// Consume each field exactly once, with its exact spelling. Report the first
// problem in the input, then the first missing required field in sorted order.
func decodeFields(args json.RawMessage, fields map[string]any, optional ...string) problem {
	malformed := problem{reason: MalformedArguments}
	d := json.NewDecoder(bytes.NewReader(args))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return malformed
	}
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return malformed
		}
		name, _ := key.(string)
		dst, ok := fields[name]
		if !ok {
			return problem{reason: UnknownField}
		}
		if seen[name] {
			return problem{DuplicateField, name}
		}
		seen[name] = true
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return malformed
		}
		// No field accepts an empty string, and an optional one must not hide it.
		if string(value) == "null" || string(value) == `""` || json.Unmarshal(value, dst) != nil {
			return problem{InvalidValue, name}
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return malformed
	}
	if _, err := d.Token(); err != io.EOF {
		return malformed
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if !seen[name] && !slices.Contains(optional, name) {
			return problem{MissingField, name}
		}
	}
	return problem{}
}
