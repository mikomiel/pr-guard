package contract

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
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
		{1, WaitEvent, `{"pull_request":1,"after":0,"timeout_ms":7200001}`, InvalidValue, "timeout_ms"},
		{1, WaitEvent, `{"pull_request":1,"after":0,"timeout_ms":1,"until":""}`, InvalidValue, "until"},
		{1, WaitEvent, `{"pull_request":1,"after":0,"timeout_ms":1,"until":"Settled"}`, InvalidValue, "until"},
		{1, WaitEvent, `{"pull_request":1,"after":0,"timeout_ms":1,"until":null}`, InvalidValue, "until"},
		{1, Status, `{"pull_request":1,"until":"settled"}`, UnknownField, ""},
		{1, Status, `{"pull_request":9007199254740992}`, InvalidValue, "pull_request"},
		{1, Status, `{"repository":"sample"}`, MissingField, "pull_request"},
		{1, Status, `{"repository":"sample","repository":"sample","pull_request":1}`, DuplicateField, "repository"},
		{1, Status, `{"repository":"../sample","pull_request":1}`, InvalidValue, "repository"},
		{1, Lanes, `{"repository":""}`, InvalidValue, "repository"},
		{1, Lanes, `{"repository":"\u0000"}`, InvalidValue, "repository"},
		{1, Lanes, `{"repository":null}`, InvalidValue, "repository"},
		{1, Lanes, `{"repository":1}`, InvalidValue, "repository"},
		{1, Lanes, `{"holder":"all"}`, InvalidValue, "holder"},
		{1, Lanes, `{"holder":null}`, InvalidValue, "holder"},
		{1, Lanes, `{"holder":""}`, InvalidValue, "holder"},
		{1, Lanes, `{"compact":"yes"}`, InvalidValue, "compact"},
		{1, CIStatus, `{"pull_request":1,"compact":"yes"}`, InvalidValue, "compact"},
		{1, CIStatus, `{"pull_request":1,"include_excerpts":null}`, InvalidValue, "include_excerpts"},
		{1, Status, `{"pull_request":1,"compact":true}`, UnknownField, ""},
		{1, Status, `{"pull_request":1,"include_excerpts":false}`, UnknownField, ""},
		{1, Status, `{"pull_request":1,"holder":"self"}`, UnknownField, ""},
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
	args := json.RawMessage(`{"timeout_ms":7200000,"pull_request":9007199254740991,"after":9007199254740990,"repository":"sample"}`)
	want := Request{Version: 1, Operation: WaitEvent, Repository: "sample", PullRequest: 1<<53 - 1, After: 1<<53 - 2, TimeoutMS: 7200000}
	event := Event{Revision: Revision{Repository: "sample", PullRequest: 1<<53 - 1, Head: strings.Repeat("a", 40)}, RunID: 1, Attempt: 1, Cursor: 1<<53 - 1, Event: EventCompleted}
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
	rev := Revision{Repository: "sample", PullRequest: 2, Head: strings.Repeat("a", 40)}
	summary := CheckSummary{rev, ConclusionSuccess}
	event := func(cursor int64, name string) Event {
		return Event{Revision: rev, RunID: 1, Attempt: 1, Cursor: cursor, Event: name}
	}
	timeout := func(cursor int64) Event { return Event{Revision: rev, Cursor: cursor, Event: EventTimeout} }
	lanes := func(repositories []string, lanes ...string) LaneList {
		list := LaneList{Repositories: repositories, Lanes: []Lane{}}
		for _, name := range lanes {
			list.Lanes = append(list.Lanes, Lane{Handle: "work-1", Repository: name, Base: rev.Head, CreatedAt: "2026-01-01T00:00:00Z", Holder: HolderNone})
		}
		return list
	}
	const settled = `{"pull_request":2,"after":5,"timeout_ms":1,"until":"settled"}`
	const pr, named, wait, last = `{"pull_request":2}`, `{"pull_request":2,"repository":"sample"}`, `{"pull_request":2,"after":5,"timeout_ms":1}`, `{"pull_request":2,"after":9007199254740991,"timeout_ms":1}`
	type matchCase struct {
		op   Operation
		args string
		data Payload
		want Outcome
	}
	cases := []matchCase{
		{Status, pr, summary, OK},
		{Status, named, summary, OK},
		{Status, pr, CheckSummary{Revision{PullRequest: 2, Head: rev.Head}, ConclusionSuccess}, Uncertain},
		{Status, pr, &summary, Uncertain},
		{Status, pr, PullState{Revision: rev, State: StateOpen}, Uncertain},
		{PublishRequirements, pr, RequiredChecks{Revision: rev}, Uncertain}, // A null list is not an empty one.
		{Lanes, `{}`, lanes([]string{}), OK},
		{Lanes, `{}`, lanes([]string{"sample", "other"}, "other"), OK},
		{Lanes, `{"repository":"sample"}`, lanes([]string{"sample"}, "sample"), OK},
		{Lanes, `{"repository":"sample"}`, lanes([]string{"sample", "other"}), Uncertain},
		{Lanes, `{"repository":"sample"}`, lanes([]string{"other"}), Uncertain},
		{Lanes, `{"repository":"sample"}`, lanes([]string{}), Uncertain},
		{Lanes, `{}`, lanes([]string{"sample"}, "other"), Uncertain},
		{Lanes, `{}`, lanes([]string{""}, ""), Uncertain},
		{Lanes, `{}`, lanes(nil), Uncertain},
		{Lanes, `{}`, LaneList{Repositories: []string{"sample"}}, Uncertain},
		{Status, pr, lanes([]string{"sample"}), Uncertain},
		{WaitEvent, wait, event(9, EventCompleted), OK}, // Cursors can have gaps.
		{WaitEvent, wait, timeout(5), OK},
		{WaitEvent, last, timeout(1<<53 - 1), OK}, // Even if no later cursor is possible.
		{WaitEvent, wait, event(5, EventTimeout), Uncertain},
		{WaitEvent, wait, Event{Revision: rev, RunID: 1, Cursor: 5, Event: EventTimeout}, Uncertain},
		{WaitEvent, wait, Event{Revision: rev, Attempt: 1, Cursor: 5, Event: EventTimeout}, Uncertain},
		{WaitEvent, wait, Event{Revision: rev, RunID: 1, Cursor: 9, Event: EventCompleted}, Uncertain},
		{WaitEvent, wait, Event{Revision: rev, Attempt: 1, Cursor: 9, Event: EventCompleted}, Uncertain},
		{WaitEvent, wait, event(5, EventCompleted), Uncertain},
		{WaitEvent, wait, event(4, EventCompleted), Uncertain},
		{WaitEvent, wait, timeout(4), Uncertain},
		{WaitEvent, wait, timeout(9), Uncertain},
		{WaitEvent, wait, event(1<<53, EventCompleted), Uncertain},
		{WaitEvent, settled, Event{Revision: rev, Cursor: 5, Event: "settled"}, OK},
		{WaitEvent, settled, timeout(5), OK},
		{WaitEvent, settled, event(9, EventCompleted), Uncertain}, // From a program that does not know until.
		{WaitEvent, settled, Event{Revision: rev, Cursor: 9, Event: "settled"}, Uncertain},
		{WaitEvent, settled, event(5, "settled"), Uncertain},
		{WaitEvent, wait, Event{Revision: rev, Cursor: 5, Event: "settled"}, Uncertain},
	}
	for _, data := range []Payload{summary, RequiredChecks{Revision: rev, Checks: []RequiredCheck{}},
		PullState{Revision: rev, State: StateOpen}, CheckList{Revision: rev, Checks: []Check{}}, event(9, EventCompleted)} {
		for number, forNumber := range map[string]Outcome{"2": OK, "3": Uncertain} {
			for name, want := range map[string]Outcome{"sample": forNumber, "other": Uncertain} {
				args := `{"repository":"` + name + `","pull_request":` + number
				if data.Operation() == WaitEvent {
					args += `,"after":5,"timeout_ms":1`
				}
				cases = append(cases, matchCase{data.Operation(), args + "}", data, want})
			}
		}
	}
	for _, tc := range cases {
		got := Read(t.Context(), func(context.Context, Request) Response {
			return Response{Version: 1, Outcome: OK, Data: tc.data}
		}, 1, tc.op, []byte(tc.args))
		if got.Outcome != tc.want || (got.Data != nil) != (tc.want == OK) {
			t.Errorf("%s %s with %+v: got %+v", tc.op, tc.args, tc.data, got)
		}
	}
}

// A result may hold only values that the contract defines.
func TestReadValues(t *testing.T) {
	id := strings.Repeat("a", 40)
	rev := Revision{Repository: "sample", PullRequest: 2, Head: id}
	check := func(run, attempt int64, conclusion string) CheckList {
		return CheckList{rev, []Check{{"unit", 1, 1, ConclusionSuccess, ""}, {"lint", run, attempt, conclusion, ""}}}
	}
	lane := func(handle string, number int64, head string) LaneList {
		first := Lane{Handle: "work-1", Repository: "sample", Base: id, CreatedAt: "2026-01-01T00:00:00Z", Holder: HolderNone}
		second := first
		second.Handle, second.PullRequest, second.Head = handle, number, head
		return LaneList{Repositories: []string{"sample"}, Lanes: []Lane{first, second}}
	}
	required := func(names ...string) RequiredChecks {
		list := RequiredChecks{Revision: rev}
		for _, name := range names {
			list.Checks = append(list.Checks, RequiredCheck{name})
		}
		return list
	}
	// Clients compare these values, so the test spells them out.
	valid := []Payload{check(1<<53-1, 1<<53-1, "failure"), check(0, 0, "pending"), check(1, 9, "canceled"), check(1, 1, "skipped"),
		lane("work-2", 1<<53-1, id), lane("work-2", 1, strings.Repeat("b", 64)), Event{rev, 1<<53 - 1, 1<<53 - 1, 9, "ci_completed"},
		Event{Revision: rev, Cursor: 5, Event: "timeout"}, PullState{rev, "open", true, "", "", nil}, PullState{rev, "closed", false, "", "", nil}, PullState{rev, "merged", false, "", "", nil},
		required("unit", "unit", "zażółć / linux"), CheckList{rev, []Check{{"unit", 1, 1, "success", ""}, {"unit", 2, 1, "failure", ""}}}}
	for _, conclusion := range []string{"pending", "success", "failure", "canceled", "skipped"} {
		valid = append(valid, CheckSummary{rev, conclusion})
	}
	invalid := []Payload{CheckSummary{rev, ""}, CheckSummary{rev, "passed"}, PullState{rev, "draft", false, "", "", nil}, PullState{rev, "", false, "", "", nil},
		PullState{rev, "open", false, "merge", "", nil}, PullState{rev, "open", false, "Wait", "", nil},
		PullState{rev, "open", false, "", "unknown_reason", nil},
		CheckList{Revision: rev}, check(1, 0, ConclusionSuccess), check(0, 1, ConclusionSuccess), check(-1, 1, ConclusionSuccess),
		check(1, -1, ConclusionSuccess), check(1<<53, 1, ConclusionSuccess), check(1, 1<<53, ConclusionSuccess), check(1, 1, ""), check(1, 1, "passed"),
		lane("../work", 1, id), lane("", 0, ""), lane("work-1", 0, ""), lane("work-2", 1, ""), lane("work-2", 0, id), lane("work-2", -1, id),
		lane("work-2", 1<<53, id), lane("work-2", 1, "main"), Event{rev, 1, 1, 9, "ci_started"}, Event{rev, 1, 1, 9, ""},
		Event{rev, 1 << 53, 1, 9, EventCompleted}, Event{rev, -1, 1, 9, EventCompleted}, Event{rev, 1, -1, 9, EventCompleted}}
	for _, next := range []string{"refresh", "fix_checks", "address_review", "release_hold", "wait", "ask_maintainer"} {
		valid = append(valid, PullState{rev, "open", false, next, "", nil})
		invalid = append(invalid, PullState{rev, "closed", false, next, "", nil}, PullState{rev, "merged", false, next, "", nil})
	}
	for _, reason := range nextStepReasons {
		valid = append(valid, PullState{rev, "open", false, "", reason, nil})
		invalid = append(invalid,
			PullState{rev, "open", false, NextWait, reason, nil},
			PullState{rev, "closed", false, "", reason, nil},
			PullState{rev, "merged", false, "", reason, nil})
	}
	excerpts := func(count int, conclusion, text string) CheckList {
		return CheckList{rev, slices.Repeat([]Check{{"unit", 1, 1, conclusion, text}}, count)}
	}
	findings := func(count int, text string) PullState {
		return PullState{rev, "open", false, "", "", slices.Repeat([]Finding{{true, text}}, count)}
	}
	// The limits count characters, not bytes.
	valid = append(valid, findings(0, ""), findings(20, strings.Repeat("ż", 1000)), PullState{rev, "merged", false, "", "", []Finding{{false, "one\n\ttwo"}}},
		excerpts(5, "failure", strings.Repeat("ż", 4000)), excerpts(1, "canceled", "one\n\ttwo"))
	invalid = append(invalid, findings(21, "text"), findings(1, strings.Repeat("a", 1001)), findings(1, ""),
		excerpts(6, "failure", "text"), excerpts(1, "failure", strings.Repeat("a", 4001)))
	for _, conclusion := range []string{"pending", "success", "skipped"} {
		invalid = append(invalid, excerpts(1, conclusion, "text"))
	}
	for _, text := range []string{"\x1b[31mred", "one\r\ntwo", "\x00", "\u0085", "text\xff"} {
		invalid = append(invalid, findings(1, text), excerpts(1, "failure", text))
	}
	for _, name := range []string{"", "\ufffd", "unit\xff"} {
		invalid = append(invalid, required("unit", name), CheckList{rev, []Check{{name, 1, 1, ConclusionSuccess, ""}}})
	}
	for _, head := range []string{"", "main", id[1:], strings.Repeat("A", 40)} {
		short := Revision{Repository: "sample", PullRequest: 2, Head: head}
		invalid = append(invalid, CheckSummary{short, ConclusionSuccess}, PullState{short, StateOpen, false, "", "", nil}, RequiredChecks{short, []RequiredCheck{}},
			CheckList{short, []Check{}}, Event{short, 1, 1, 9, EventCompleted}, Event{Revision: short, Cursor: 5, Event: EventTimeout})
	}
	for i, data := range append(valid, invalid...) {
		args, want := `{"pull_request":2}`, OK
		switch data.Operation() {
		case Lanes:
			args = `{}`
		case WaitEvent:
			args = `{"pull_request":2,"after":5,"timeout_ms":1}`
		}
		if i >= len(valid) {
			want = Uncertain
		}
		got := Read(t.Context(), func(context.Context, Request) Response {
			return Response{Version: 1, Outcome: OK, Data: data}
		}, 1, data.Operation(), []byte(args))
		if got.Outcome != want || (got.Data != nil) != (want == OK) {
			t.Errorf("%T %+v: got %+v, want %s", data, data, got, want)
		}
	}
}

// A backend can explain its own reply, but only with codes and names that the
// contract defines for that outcome.
func TestBackendReasons(t *testing.T) {
	summary := CheckSummary{Revision{Repository: "sample", PullRequest: 1, Head: strings.Repeat("a", 40)}, ConclusionSuccess}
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

func TestReadProjection(t *testing.T) {
	id := strings.Repeat("a", 40)
	rev := Revision{Repository: "sample", PullRequest: 2, Head: id}
	laneList := LaneList{
		Repositories: []string{"sample"},
		Lanes: []Lane{
			{Handle: "w1", Repository: "sample", Base: id, CreatedAt: "2026-01-01T00:00:00Z", Holder: HolderSelf, Path: "/tmp/w1"},
			{Handle: "w2", Repository: "sample", Base: id, CreatedAt: "2026-01-01T00:00:00Z", Holder: HolderOther, Path: "/tmp/w2"},
			{Handle: "w3", Repository: "sample", Base: id, CreatedAt: "2026-01-01T00:00:00Z", Holder: HolderNone, Path: "/tmp/w3"},
		},
	}
	sendLanes := func(args string) LaneList {
		got := Read(t.Context(), func(context.Context, Request) Response {
			return Response{Version: 1, Outcome: OK, Data: laneList}
		}, 1, Lanes, json.RawMessage(args))
		if got.Outcome != OK {
			t.Fatalf("lanes %s: %+v", args, got)
		}
		return got.Data.(LaneList)
	}
	for _, holder := range []string{HolderSelf, HolderOther, HolderNone} {
		got := sendLanes(`{"holder":"` + holder + `"}`)
		if len(got.Lanes) != 1 || got.Lanes[0].Holder != holder || got.Lanes[0].Path == "" {
			t.Errorf("holder=%s: got %+v", holder, got.Lanes)
		}
	}
	if got := sendLanes(`{"compact":true,"holder":"self"}`); len(got.Lanes) != 1 || got.Lanes[0].Path != "" || laneList.Lanes[0].Path == "" {
		t.Errorf("compact self: got %+v (orig path=%q)", got.Lanes, laneList.Lanes[0].Path)
	}
	if got := sendLanes(`{"compact":false}`); len(got.Lanes) != 3 || got.Lanes[0].Path != "/tmp/w1" {
		t.Errorf("compact=false: got %+v", got.Lanes)
	}

	checkList := CheckList{
		Revision: rev,
		Checks: []Check{
			{Name: "pass", Conclusion: ConclusionSuccess},
			{Name: "skip", Conclusion: ConclusionSkipped},
			{Name: "fail", Conclusion: ConclusionFailure, Excerpt: "boom"},
			{Name: "pend", Conclusion: ConclusionPending},
		},
	}
	sendCI := func(args string) CheckList {
		got := Read(t.Context(), func(context.Context, Request) Response {
			return Response{Version: 1, Outcome: OK, Data: checkList}
		}, 1, CIStatus, json.RawMessage(args))
		if got.Outcome != OK {
			t.Fatalf("ci_status %s: %+v", args, got)
		}
		return got.Data.(CheckList)
	}
	if got := sendCI(`{"pull_request":2}`); len(got.Checks) != 4 || got.Checks[2].Excerpt != "boom" {
		t.Errorf("default ci: %+v", got.Checks)
	}
	if got := sendCI(`{"pull_request":2,"compact":true}`); len(got.Checks) != 2 || got.Checks[0].Name != "fail" || got.Checks[0].Excerpt != "" || got.Checks[1].Name != "pend" || checkList.Checks[2].Excerpt != "boom" {
		t.Errorf("compact ci: %+v (orig excerpt=%q)", got.Checks, checkList.Checks[2].Excerpt)
	}
	if got := sendCI(`{"pull_request":2,"include_excerpts":false}`); len(got.Checks) != 4 || got.Checks[2].Excerpt != "" || checkList.Checks[2].Excerpt != "boom" {
		t.Errorf("include_excerpts=false: %+v", got.Checks)
	}
	if got := sendCI(`{"pull_request":2,"include_excerpts":true}`); len(got.Checks) != 4 || got.Checks[2].Excerpt != "boom" {
		t.Errorf("include_excerpts=true: %+v", got.Checks)
	}
}
