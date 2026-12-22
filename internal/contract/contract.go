// Package contract defines versioned requests and backend results.
package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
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

type Response struct {
	Version int     `json:"version"`
	Outcome Outcome `json:"outcome"`
	Data    Payload `json:"data,omitempty"`
}

type Backend func(context.Context, Request) Response

// Read validates the caller's version and arguments before invoking a backend once.
func Read(ctx context.Context, backend Backend, version int, op Operation, args json.RawMessage) Response {
	req := Request{Version: version, Operation: op}
	if version != Version || !req.parse(args) {
		return Response{Version: version, Outcome: Invalid}
	}
	if ctx.Err() != nil {
		return Response{Version: version, Outcome: Canceled}
	}
	if backend == nil {
		return Response{Version: version, Outcome: Refused}
	}

	res := backend(ctx, req)
	if res.Version == version {
		switch res.Outcome {
		case OK:
			if reflect.ValueOf(res.Data).Kind() == reflect.Struct && res.Data.Operation() == op {
				return res
			}
		case Invalid, Refused, Canceled, Uncertain:
			if res.Data == nil {
				return res
			}
		}
	}
	// A mismatched or malformed reply cannot establish what happened.
	return Response{Version: version, Outcome: Uncertain}
}

func (r *Request) parse(args json.RawMessage) bool {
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
		return false
	}

	if !decodeFields(args, fields) {
		return false
	}
	if r.Operation == WaitEvent && (r.After < 0 || r.After > 1 || r.TimeoutMS < 1 || r.TimeoutMS > 30000) {
		return false
	}
	return r.Operation == Lanes || r.PullRequest > 0
}

// Consume each required field exactly once, with its exact spelling.
func decodeFields[T int | string | json.RawMessage](args json.RawMessage, fields map[string]*T) bool {
	d := json.NewDecoder(bytes.NewReader(args))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return false
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return false
		}
		name, ok := key.(string)
		dst := fields[name]
		var value *T
		if !ok || dst == nil || d.Decode(&value) != nil || value == nil {
			return false
		}
		*dst = *value
		delete(fields, name)
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || len(fields) != 0 {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}
