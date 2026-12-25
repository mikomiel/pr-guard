package contract

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRefreshArguments(t *testing.T) {
	type result struct {
		reason Reason // Empty if the backend gets the request.
		field  string
	}
	check := func(args string, want result, sent []any, req any, got Response) {
		t.Helper()
		if want.reason != "" {
			if len(sent) != 0 || got != (Response{Version: 1, Outcome: Invalid, Reason: want.reason, Field: want.field}) {
				t.Errorf("%s: sent %+v, got %+v", args, sent, got)
			}
		} else if len(sent) != 1 || !reflect.DeepEqual(sent[0], req) {
			t.Errorf("%s: sent %+v, want %+v", args, sent, req)
		}
	}
	refused := Response{Version: 1, Outcome: Refused, Reason: LocalChanges}
	for args, want := range map[string]result{
		`{"handle":"work-1"}`:                   {},
		`{}`:                                    {MissingField, "handle"},
		`{"handle":"../work"}`:                  {InvalidValue, "handle"},
		`{"handle":"work-1","base":"main"}`:     {UnknownField, ""},
		`{"handle":"work-1","force":true}`:      {UnknownField, ""},
		`{"handle":"work-1","step":"complete"}`: {UnknownField, ""},
	} {
		var sent []any
		got := Refresh(t.Context(), func(_ context.Context, r RefreshRequest) Response {
			sent = append(sent, r)
			return refused
		}, 1, []byte(args))
		check(args, want, sent, RefreshRequest{1, "work-1"}, got)
	}
	for args, want := range map[string]result{
		`{"handle":"work-1","step":"complete"}`:                    {},
		`{"handle":"work-1","step":"abort"}`:                       {},
		`{"handle":"work-1"}`:                                      {MissingField, "step"},
		`{"step":"abort"}`:                                         {MissingField, "handle"},
		`{"handle":"../work","step":"abort"}`:                      {InvalidValue, "handle"},
		`{"handle":"work-1","step":""}`:                            {InvalidValue, "step"},
		`{"handle":"work-1","step":"Abort"}`:                       {InvalidValue, "step"},
		`{"handle":"work-1","step":"advance"}`:                     {InvalidValue, "step"},
		`{"handle":"work-1","step":true}`:                          {InvalidValue, "step"},
		`{"handle":"work-1","step":"complete","paths":["a file"]}`: {UnknownField, ""},

		`{"handle":"work-1","step":"complete","keep":["a file","docs/b"]}`:  {},
		`{"handle":"work-1","step":"complete","keep":[]}`:                   {},
		`{"handle":"work-1","step":"abort","keep":[]}`:                      {},
		`{"handle":"work-1","step":"abort","keep":["a file"]}`:              {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":null}`:                 {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":"a file"}`:             {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":[null]}`:               {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":[1]}`:                  {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":["a","b","a"]}`:        {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":["../a"]}`:             {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":["/srv/a"]}`:           {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":["a/"]}`:               {InvalidValue, "keep"},
		"{\"handle\":\"work-1\",\"step\":\"complete\",\"keep\":[\"\xff\"]}": {InvalidValue, "keep"},
		`{"handle":"work-1","step":"complete","keep":["a"],"keep":["b"]}`:   {DuplicateField, "keep"},
	} {
		var sent []any
		got := Resolve(t.Context(), func(_ context.Context, r ResolveRequest) Response {
			sent = append(sent, r)
			return refused
		}, 1, []byte(args))
		req := ResolveRequest{Version: 1, Handle: "work-1", Step: "complete"}
		if strings.Contains(args, "abort") {
			req.Step = "abort"
		}
		if strings.Contains(args, `[]`) {
			req.Keep = []string{}
		} else if strings.Contains(args, "keep") {
			req.Keep = []string{"a file", "docs/b"}
		}
		check(args, want, sent, req, got)
	}
}

func TestRefreshReplies(t *testing.T) {
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	reply := func(state string, paths ...string) Refreshed {
		return Refreshed{"sample", "work-1", base, head, state, paths, false}
	}
	with := func(r Refreshed, change func(*Refreshed)) Refreshed {
		change(&r)
		return r
	}
	refresh := func(res Response) Response {
		return Refresh(t.Context(), func(context.Context, RefreshRequest) Response { return res }, 1, []byte(`{"handle":"work-1"}`))
	}
	resolve := func(step string) func(Response) Response {
		return func(res Response) Response {
			return Resolve(t.Context(), func(context.Context, ResolveRequest) Response { return res }, 1, []byte(`{"handle":"work-1","step":"`+step+`"}`))
		}
	}
	complete, abort := resolve("complete"), resolve("abort")
	resolved := reply("resolving")
	resolved.Paths = []string{} // Every conflict is resolved, but the merge is still held.
	cut := with(reply("resolving", "main.go"), func(r *Refreshed) { r.Truncated = true })
	type replyCase struct {
		call          func(Response) Response
		data          Payload
		ok, uncertain bool // Whether that outcome keeps the data.
	}
	// Clients compare the states, so the test spells them out.
	cases := []replyCase{
		{refresh, reply("current"), true, true}, {refresh, reply("updated"), true, true}, {refresh, reply("aborted"), false, false},
		{refresh, reply("conflicted", "main.go", "docs/a b"), true, true}, {refresh, reply("resolving", "main.go"), true, true},
		{refresh, resolved, true, true}, {refresh, cut, true, true},
		{refresh, with(reply("updated"), func(r *Refreshed) { r.Head = base }), true, true}, // No commit of its own.
		{complete, reply("updated"), true, true}, {complete, reply("aborted"), false, false}, {complete, reply("current"), false, false},
		{abort, reply("aborted"), true, true}, {abort, reply("updated"), false, false},
		{complete, reply("resolving", "main.go"), false, true}, {abort, resolved, false, true}, {complete, reply("conflicted", "main.go"), false, false},
		{complete, nil, false, false}, {complete, Retired{"sample", "work-1", []Kept{}}, false, false},
	}
	for _, bad := range []Refreshed{
		reply(""), reply("merged"), reply("conflicted"), reply("resolving"), reply("current", "main.go"), reply("updated", "main.go"),
		reply("conflicted", "/srv/main.go"), reply("conflicted", "../main.go"), reply("conflicted", ""), reply("conflicted", "a", "a"),
		with(resolved, func(r *Refreshed) { r.Truncated = true }), with(reply("current"), func(r *Refreshed) { r.Truncated = true }),
		with(reply("conflicted"), func(r *Refreshed) { r.Paths = []string{} }), with(reply("current"), func(r *Refreshed) { r.Paths = []string{} }),
		with(reply("current"), func(r *Refreshed) { r.Handle = "work-2" }), with(reply("current"), func(r *Refreshed) { r.Repository = "" }),
		with(reply("current"), func(r *Refreshed) { r.Base = "main" }), with(reply("current"), func(r *Refreshed) { r.Head = "" }),
		with(reply("current"), func(r *Refreshed) { r.Head = strings.Repeat("b", 64) }),
	} {
		cases = append(cases, replyCase{refresh, bad, false, false})
	}
	for _, tc := range cases {
		for outcome, keep := range map[Outcome]bool{OK: tc.ok, Uncertain: tc.uncertain} {
			want := Response{Version: 1, Outcome: Uncertain}
			if keep {
				want = Response{Version: 1, Outcome: outcome, Data: tc.data}
			}
			if got := tc.call(Response{Version: 1, Outcome: outcome, Data: tc.data}); !reflect.DeepEqual(got, want) {
				t.Errorf("%s %+v: got %+v", outcome, tc.data, got)
			}
		}
	}
	// A client must be able to tell an empty list from an absent one.
	for want, data := range map[string]Refreshed{`"resolving","paths":[]}`: resolved, `"current"}`: reply("current")} {
		if raw, err := json.Marshal(data); err != nil || !strings.HasSuffix(string(raw), want) {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
