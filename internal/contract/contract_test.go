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
	}{
		{0, Lanes, `{}`},
		{2, Status, `{"pull_request":1}`},
		{1, "other", `{}`},
		{1, Lanes, `null`},
		{1, Lanes, `{} {}`},
		{1, Lanes, `{"pull_request":1}`},
		{1, Status, `{"pull_request":1,"after":0}`},
		{1, Status, `{"pull_request":1,"pull\u005frequest":2}`},
		{1, Status, `{"Pull_Request":1}`},
		{1, Status, `{"pull_request":1.0}`},
		{1, Status, `{"pull_request":0}`},
		{1, WaitEvent, `{"pull_request":1,"timeout_ms":1}`},
		{1, WaitEvent, `{"pull_request":1,"after":null,"timeout_ms":1}`},
		{1, WaitEvent, `{"pull_request":1,"after":2,"timeout_ms":1}`},
		{1, WaitEvent, `{"pull_request":1,"after":0,"timeout_ms":30001}`},
	} {
		got := Read(t.Context(), never, tc.version, tc.op, json.RawMessage(tc.args))
		if got.Version != tc.version || got.Outcome != Invalid || got.Data != nil {
			t.Errorf("%+v: got %+v", tc, got)
		}
	}
}

type fixture struct{ op Operation }

func (f fixture) Operation() Operation { return f.op }

func TestReadOnce(t *testing.T) {
	args := json.RawMessage(`{"timeout_ms":30000,"pull_request":2,"after":1}`)
	want := Request{Version: 1, Operation: WaitEvent, PullRequest: 2, After: 1, TimeoutMS: 30000}
	for _, tc := range []struct {
		reply Response
		want  Outcome
	}{
		{Response{Version: 1, Outcome: OK, Data: fixture{WaitEvent}}, OK},
		{Response{Version: 1, Outcome: Refused}, Refused},
		{Response{Version: 1, Outcome: Invalid}, Invalid},
		{Response{Version: 1, Outcome: Canceled}, Canceled},
		{Response{Version: 1, Outcome: Uncertain}, Uncertain},
		{Response{Version: 2, Outcome: Refused}, Uncertain},
		{Response{Version: 1, Outcome: "other"}, Uncertain},
		{Response{Version: 1, Outcome: OK, Data: fixture{Lanes}}, Uncertain},
		{Response{Version: 1, Outcome: OK, Data: (*fixture)(nil)}, Uncertain},
		{Response{Version: 1, Outcome: Refused, Data: fixture{WaitEvent}}, Uncertain},
		{Response{Version: 1, Outcome: Uncertain, Data: fixture{WaitEvent}}, Uncertain},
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

func TestUnavailableAndCanceled(t *testing.T) {
	args := json.RawMessage(`{}`)
	if got := Read(t.Context(), nil, 1, Lanes, args); got.Outcome != Refused {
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
