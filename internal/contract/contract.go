// Package contract defines versioned requests and backend results.
package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"reflect"
	"slices"
)

const Version = 1

type Operation string

const (
	Status              Operation = "status"
	Lanes               Operation = "lanes"
	PublishRequirements Operation = "publish_requirements"
	WorkflowStatus      Operation = "workflow_status"
	CIStatus            Operation = "ci_status"
	WaitEvent           Operation = "wait_event"

	// Workspace operations. Read does not accept them.
	OpPrepare Operation = "prepare"
	OpPreview Operation = "preview"
	OpPublish Operation = "publish"
)

// Request contains only validated arguments for the selected operation.
type Request struct {
	Version     int
	Operation   Operation
	PullRequest int
	After       int
	TimeoutMS   int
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

// Response has a Reason only if invalid or refused, and a Field only if the
// reason is about one known argument.
type Response struct {
	Version int     `json:"version"`
	Outcome Outcome `json:"outcome"`
	Reason  Reason  `json:"reason,omitempty"`
	Field   string  `json:"field,omitempty"`
	Data    Payload `json:"data,omitempty"`
}

type Backend func(context.Context, Request) Response

// Read validates the caller's version and arguments before invoking a backend once.
func Read(ctx context.Context, backend Backend, version int, op Operation, args json.RawMessage) Response {
	req := Request{Version: version, Operation: op}
	bad := req.parse(args)
	return dispatch(ctx, backend, version, req, bad, func(outcome Outcome, data Payload) bool {
		return outcome == OK && reflect.ValueOf(data).Kind() == reflect.Struct && data.Operation() == op
	})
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
				return rejection(version, res.Outcome, problem{res.Reason, res.Field})
			}
		}
	}
	// A mismatched or malformed reply cannot establish what happened.
	return Response{Version: version, Outcome: Uncertain}
}

func (r *Request) parse(args json.RawMessage) problem {
	fields := map[string]*int{}
	switch r.Operation {
	case Lanes:
	case Status, PublishRequirements, WorkflowStatus, CIStatus, WaitEvent:
		fields["pull_request"] = &r.PullRequest
		if r.Operation == WaitEvent {
			fields["after"] = &r.After
			fields["timeout_ms"] = &r.TimeoutMS
		}
	default:
		return problem{reason: UnknownOperation}
	}

	if bad := decodeFields(args, fields); bad != (problem{}) {
		return bad
	}
	switch {
	case r.Operation != Lanes && r.PullRequest < 1:
		return problem{InvalidValue, "pull_request"}
	case r.Operation == WaitEvent && (r.After < 0 || r.After > 1):
		return problem{InvalidValue, "after"}
	case r.Operation == WaitEvent && (r.TimeoutMS < 1 || r.TimeoutMS > 30000):
		return problem{InvalidValue, "timeout_ms"}
	}
	return problem{}
}

// Consume each required field exactly once, with its exact spelling. Report the
// first problem in the input, then the first missing field in sorted order.
func decodeFields[T int | string | json.RawMessage](args json.RawMessage, fields map[string]*T) problem {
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
		dst := fields[name]
		if dst == nil {
			return problem{reason: UnknownField}
		}
		if seen[name] {
			return problem{DuplicateField, name}
		}
		seen[name] = true
		var value *T
		var mistyped *json.UnmarshalTypeError
		if err := d.Decode(&value); err != nil && !errors.As(err, &mistyped) {
			return malformed
		}
		if value == nil || mistyped != nil {
			return problem{InvalidValue, name}
		}
		*dst = *value
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return malformed
	}
	if _, err := d.Token(); err != io.EOF {
		return malformed
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if !seen[name] {
			return problem{MissingField, name}
		}
	}
	return problem{}
}
