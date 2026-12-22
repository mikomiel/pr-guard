package contract

import (
	"context"
	"encoding/json"
	"testing"
)

func TestInvalidBeforeDispatch(t *testing.T) {
	never := func(context.Context, Request) Response {
		t.Fatal("invalid request reached the backend")
		return Response{}
	}
	for _, tc := range []struct {
		version int
		op      Operation
		args    string
		reason  Reason
		field   string
	}{
		{0, Lanes, `{}`, UnsupportedVersion, ""},
		{2, Status, `{"pull_request":1}`, UnsupportedVersion, ""},
		{2, Status, `{"pull_request":0}`, UnsupportedVersion, ""},
		{2, "other", `null`, UnsupportedVersion, ""},
		{1, "other", `{}`, UnknownOperation, ""},
		{1, WaitEvent, `{}`, MissingField, "after"},
		{1, Status, `{"pull_request":`, MalformedArguments, ""},
		{1, Status, `{"pull_request":1e99}`, InvalidValue, "pull_request"},
		{1, Lanes, `null`, MalformedArguments, ""},
		{1, Lanes, `{} {}`, MalformedArguments, ""},
		{1, Lanes, `{"pull_request":1}`, UnknownField, ""},
		{1, Status, `{"pull_request":1,"after":0}`, UnknownField, ""},
		{1, Status, `{"pull_request":1,"pull\u005frequest":2}`, DuplicateField, "pull_request"},
		{1, Status, `{"Pull_Request":1}`, UnknownField, ""},
		{1, Status, `{"pull_request":1.0}`, InvalidValue, "pull_request"},
		{1, Status, `{"pull_request":0}`, InvalidValue, "pull_request"},
		{1, WaitEvent, `{"pull_request":1,"timeout_ms":1}`, MissingField, "after"},
		{1, WaitEvent, `{"pull_request":1,"after":null,"timeout_ms":1}`, InvalidValue, "after"},
		{1, WaitEvent, `{"pull_request":1,"after":-1,"timeout_ms":1}`, InvalidValue, "after"},
		{1, WaitEvent, `{"pull_request":1,"after":9007199254740992,"timeout_ms":1}`, InvalidValue, "after"},
		{1, WaitEvent, `{"pull_request":1,"after":0,"timeout_ms":0}`, InvalidValue, "timeout_ms"},
		{1, WaitEvent, `{"pull_request":1,"after":0,"timeout_ms":600001}`, InvalidValue, "timeout_ms"},
		{1, Status, `{"pull_request":9007199254740992}`, InvalidValue, "pull_request"},
		{1, Status, `{"repository":"sample"}`, MissingField, "pull_request"},
		{1, Status, `{"repository":"sample","repository":"sample","pull_request":1}`, DuplicateField, "repository"},
		{1, Status, `{"repository":"../sample","pull_request":1}`, InvalidValue, "repository"},
		{1, Lanes, `{"repository":""}`, InvalidValue, "repository"},
		{1, Lanes, `{"repository":"\u0000"}`, InvalidValue, "repository"},
		{1, Lanes, `{"repository":null}`, InvalidValue, "repository"},
		{1, Lanes, `{"repository":1}`, InvalidValue, "repository"},
	} {
		got := Read(t.Context(), never, tc.version, tc.op, json.RawMessage(tc.args))
		if got.Version != tc.version || got.Outcome != Invalid || got.Data != nil || got.Reason != tc.reason || got.Field != tc.field {
			t.Errorf("%+v: got %+v", tc, got)
		}
	}
}

// fixture claims an operation without being its public type.
type fixture struct{ op Operation }

func (f fixture) Operation() Operation { return f.op }

func TestReadOnce(t *testing.T) {
	args := json.RawMessage(`{"timeout_ms":600000,"pull_request":9007199254740991,"after":9007199254740990,"repository":"sample"}`)
	want := Request{Version: 1, Operation: WaitEvent, Repository: "sample", PullRequest: 1<<53 - 1, After: 1<<53 - 2, TimeoutMS: 600000}
	event := Event{Run: Run{Revision: Revision{Repository: "sample", PullRequest: 1<<53 - 1}}, Cursor: 1<<53 - 1, Event: "done"}
	for _, tc := range []struct {
		reply Response
		want  Outcome
	}{
		{Response{Version: 1, Outcome: OK, Data: event}, OK},
		{Response{Version: 1, Outcome: Refused}, Refused},
		{Response{Version: 1, Outcome: Invalid}, Invalid},
		{Response{Version: 1, Outcome: Canceled}, Canceled},
		{Response{Version: 1, Outcome: Uncertain}, Uncertain},
		{Response{Version: 2, Outcome: Refused}, Uncertain},
		{Response{Version: 1, Outcome: "other"}, Uncertain},
		{Response{Version: 1, Outcome: OK, Data: fixture{WaitEvent}}, Uncertain},
		{Response{Version: 1, Outcome: OK, Data: (*Event)(nil)}, Uncertain},
		{Response{Version: 1, Outcome: Refused, Data: event}, Uncertain},
		{Response{Version: 1, Outcome: Uncertain, Data: event}, Uncertain},
	} {
		calls := 0
		backend := func(_ context.Context, req Request) Response {
			calls++
			if req != want {
				t.Fatalf("got %+v, want %+v", req, want)
			}
			return tc.reply
		}
		got := Read(t.Context(), backend, 1, WaitEvent, args)
		if calls != 1 || got.Version != 1 || got.Outcome != tc.want ||
			(got.Outcome == OK && got.Data != tc.reply.Data) ||
			(got.Outcome != OK && got.Data != nil) {
			t.Errorf("reply %+v: got %+v after %d calls", tc.reply, got, calls)
		}
	}
}

// A result about anything other than the request is not an answer to it.
func TestReadMatchesRequest(t *testing.T) {
	rev := Revision{Repository: "sample", PullRequest: 2}
	event := func(cursor int64, name string) Event {
		return Event{Run: Run{Revision: rev}, Cursor: cursor, Event: name}
	}
	const pr, named, wait = `{"pull_request":2}`, `{"pull_request":2,"repository":"sample"}`, `{"pull_request":2,"after":5,"timeout_ms":1}`
	for _, tc := range []struct {
		op   Operation
		args string
		data Payload
		want Outcome
	}{
		{Status, pr, CheckSummary{Revision: rev}, OK},
		{Status, named, CheckSummary{Revision: rev}, OK},
		{Status, `{"pull_request":2,"repository":"other"}`, CheckSummary{Revision: rev}, Uncertain},
		{Status, `{"pull_request":3}`, CheckSummary{Revision: rev}, Uncertain},
		{Status, pr, CheckSummary{Revision: Revision{PullRequest: 2}}, Uncertain},
		{Status, pr, &CheckSummary{Revision: rev}, Uncertain},
		{Status, pr, PullState{Revision: rev}, Uncertain},
		{WorkflowStatus, named, PullState{Revision: rev}, OK},
		{PublishRequirements, named, RequiredChecks{Revision: rev}, OK},
		{CIStatus, named, CheckResult{Run: Run{Revision: rev}}, OK},
		{Lanes, `{}`, LaneList{}, OK},
		{Lanes, `{}`, LaneList{Lanes: []Lane{{Repository: "sample"}, {Repository: "other"}}}, OK},
		{Lanes, `{"repository":"sample"}`, LaneList{Lanes: []Lane{{Repository: "sample"}, {Repository: "other"}}}, Uncertain},
		{Lanes, `{}`, LaneList{Lanes: []Lane{{}}}, Uncertain},
		{Status, pr, LaneList{}, Uncertain},
		{WaitEvent, wait, event(9, "done"), OK}, // Cursors can have gaps.
		{WaitEvent, wait, event(5, EventTimeout), OK},
		{WaitEvent, wait, event(5, "done"), Uncertain},
		{WaitEvent, wait, event(4, "done"), Uncertain},
		{WaitEvent, wait, event(4, EventTimeout), Uncertain},
		{WaitEvent, wait, event(9, EventTimeout), Uncertain},
		{WaitEvent, wait, event(1<<53, "done"), Uncertain},
	} {
		got := Read(t.Context(), func(context.Context, Request) Response {
			return Response{Version: 1, Outcome: OK, Data: tc.data}
		}, 1, tc.op, []byte(tc.args))
		if got.Outcome != tc.want || (got.Data != nil) != (tc.want == OK) {
			t.Errorf("%s %s with %+v: got %+v", tc.op, tc.args, tc.data, got)
		}
	}
}

// A backend can explain its own reply, but only with codes and names that the
// contract defines for that outcome.
func TestBackendReasons(t *testing.T) {
	summary := CheckSummary{Revision: Revision{Repository: "sample", PullRequest: 1}}
	for _, tc := range []struct{ reply, want Response }{
		{Response{Outcome: Refused, Reason: StaleRevision}, Response{Outcome: Refused, Reason: StaleRevision}},
		{Response{Outcome: Invalid, Reason: InvalidValue, Field: "after"}, Response{Outcome: Invalid, Reason: InvalidValue, Field: "after"}},
		{Response{Outcome: Invalid, Reason: InvalidValue, Field: "synthetic-marker"}, Response{Outcome: Invalid, Reason: InvalidValue}},
		{Response{Outcome: Refused, Reason: "synthetic-marker"}, Response{Outcome: Refused}},
		{Response{Outcome: Refused, Reason: MissingField, Field: "after"}, Response{Outcome: Refused}},
		{Response{Outcome: Refused, Reason: NotFound, Field: "pull_request"}, Response{Outcome: Refused, Reason: NotFound, Field: "pull_request"}},
		{Response{Outcome: Refused, Reason: StaleRevision, Field: "base"}, Response{Outcome: Refused, Reason: StaleRevision, Field: "base"}},
		{Response{Outcome: Refused, Reason: NotFound, Field: "synthetic-marker"}, Response{Outcome: Refused, Reason: NotFound}},
		{Response{Outcome: Refused, Reason: BackendUnavailable, Field: "after"}, Response{Outcome: Refused, Reason: BackendUnavailable}},
		{Response{Outcome: Invalid, Reason: UnknownField, Field: "after"}, Response{Outcome: Invalid, Reason: UnknownField}},
		{Response{Outcome: Canceled, Reason: NotFound}, Response{Outcome: Canceled}},
		{Response{Outcome: Uncertain, Reason: NotFound}, Response{Outcome: Uncertain}},
		{Response{Outcome: OK, Data: summary, Reason: NotFound, Field: "after"}, Response{Outcome: OK, Data: summary}},
	} {
		tc.reply.Version, tc.want.Version = 1, 1
		got := Read(t.Context(), func(context.Context, Request) Response { return tc.reply }, 1, Status, []byte(`{"pull_request":1}`))
		if got != tc.want {
			t.Errorf("reply %+v: got %+v, want %+v", tc.reply, got, tc.want)
		}
	}
}

func TestUnavailableAndCanceled(t *testing.T) {
	args := json.RawMessage(`{}`)
	if got := Read(t.Context(), nil, 1, Lanes, args); got.Outcome != Refused || got.Reason != BackendUnavailable {
		t.Errorf("missing backend: %+v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := Read(ctx, func(context.Context, Request) Response {
		t.Fatal("canceled request reached the backend")
		return Response{}
	}, 1, Lanes, args)
	if got.Outcome != Canceled {
		t.Errorf("canceled: %+v", got)
	}
}
