package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestPublishContract(t *testing.T) {
	base, tip, head := strings.Repeat("a", 40), strings.Repeat("e", 40), strings.Repeat("b", 40)
	snapshot := strings.Repeat("c", 64)
	args := `{"handle":"work-1","base":"` + base + `","expected_tip":"` + tip + `","snapshot":"` + snapshot + `","paths":["note"]}`
	never := func(context.Context, PublishRequest) Response {
		t.Fatal("unexpected publication")
		return Response{}
	}
	for _, bad := range []string{
		args[:len(args)-1] + `,"branch":"main"}`, args[:len(args)-1] + `,"owner":"other"}`,
		args[:len(args)-1] + `,"paths":["two"]}`, strings.Replace(args, "work-1", "../work", 1),
		strings.Replace(args, base, "main", 1), strings.Replace(args, snapshot, "", 1),
		strings.Replace(args, `"note"`, `"a","a"`, 1),
		strings.Replace(args, "note", `\ud800`, 1),
		strings.Replace(args, "note", "../other", 1), strings.Replace(args, "note", "/other", 1),
	} {
		if got := Publish(t.Context(), never, 1, []byte(bad)); got.Outcome != Invalid {
			t.Fatal(got)
		}
	}
	if got := Publish(t.Context(), never, 1, []byte(strings.Replace(args, "note", "\xff", 1))); got.Reason != InvalidValue || got.Field != "paths" {
		t.Fatal(got)
	}
	if got := Publish(t.Context(), never, 2, []byte(args)); got.Outcome != Invalid || got.Version != 2 {
		t.Fatal(got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := Publish(ctx, never, 1, []byte(args)); got.Outcome != Canceled {
		t.Fatal(got)
	}
	local := Publication{Handle: "work-1", Base: base, ExpectedTip: tip, Snapshot: snapshot, Commit: head}
	pushed := local
	pushed.RemoteTip = head
	wrong := pushed
	wrong.Snapshot = strings.Repeat("d", 64)
	diverged, unchanged, short, long, unread, unseen := local, local, local, local, pushed, local
	diverged.RemoteTip = strings.Repeat("d", 40)
	unchanged.RemoteTip = tip // Observed, but the push has not arrived.
	short.RemoteTip = "main"
	long.RemoteTip = strings.Repeat("d", 64)
	unread.Commit = "" // The reply to the commit was lost, but the tip is known.
	unseen.Commit = ""
	type replyCase struct {
		reply Response
		want  Outcome
		data  Payload
	}
	cases := []replyCase{
		{Response{Version: 1, Outcome: OK, Data: pushed}, OK, pushed},
		{Response{Version: 1, Outcome: Uncertain, Data: local}, Uncertain, local},
		{Response{Version: 1, Outcome: Uncertain, Data: pushed}, Uncertain, pushed},
		{Response{Version: 1, Outcome: Uncertain, Data: diverged}, Uncertain, diverged},
		{Response{Version: 1, Outcome: Uncertain, Data: unchanged}, Uncertain, unchanged},
		{Response{Version: 1, Outcome: Uncertain, Data: short}, Uncertain, nil},
		{Response{Version: 1, Outcome: Uncertain, Data: long}, Uncertain, nil},
		{Response{Version: 1, Outcome: Uncertain, Data: unread}, Uncertain, unread},
		{Response{Version: 1, Outcome: Uncertain, Data: unseen}, Uncertain, nil},
		{Response{Version: 1, Outcome: OK, Data: unread}, Uncertain, nil},
		{Response{Version: 1, Outcome: OK, Data: diverged}, Uncertain, nil},
		{Response{Version: 1, Outcome: OK, Data: local}, Uncertain, nil},
		{Response{Version: 1, Outcome: OK, Data: wrong}, Uncertain, nil},
		{Response{Version: 2, Outcome: OK, Data: pushed}, Uncertain, nil},
		{Response{Version: 1, Outcome: Refused, Data: local}, Uncertain, nil},
		{Response{}, Uncertain, nil},
	}
	// Neither outcome may carry a commit that this publication cannot have made.
	for _, ids := range [][2]string{{"main", head}, {"main", "main"}, {base, base}, {tip, tip}, {base, ""}, {tip, ""}, {"", ""}} {
		p := local
		p.Commit, p.RemoteTip = ids[0], ids[1]
		for _, outcome := range []Outcome{OK, Uncertain} {
			cases = append(cases, replyCase{Response{Version: 1, Outcome: outcome, Data: p}, Uncertain, nil})
		}
	}
	for _, tc := range cases {
		calls := 0
		got := Publish(t.Context(), func(_ context.Context, req PublishRequest) Response {
			calls++
			if req.Version != 1 || len(req.Paths) != 1 || req.Paths[0] != "note" {
				t.Fatal(req)
			}
			return tc.reply
		}, 1, []byte(args))
		if calls != 1 || got.Version != 1 || got.Outcome != tc.want || got.Data != tc.data {
			t.Fatalf("%+v: %d calls, got %+v", tc.reply, calls, got)
		}
	}
}

func TestPublishText(t *testing.T) {
	base, snapshot := strings.Repeat("a", 40), strings.Repeat("c", 64)
	args := `{"handle":"work-1","base":"` + base + `","expected_tip":"` + base + `","snapshot":"` + snapshot + `","paths":["note"]`
	many := func(n int) string {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf(`"input-%d":"a"`, i)
		}
		return `,"inputs":{` + strings.Join(names, ",") + `}`
	}
	for _, tc := range []struct{ add, field string }{
		{`,"title":"Fix the parser","body":"It failed.\n\n\tSee the test.","inputs":{"risk":"low","areas":["docs","code"]}`, ""},
		{`,"title":"` + strings.Repeat("ż", 256) + `","body":"` + strings.Repeat("a", 60000) + `"`, ""},
		{`,"title":"Fix the parser"`, ""},
		{`,"body":"It failed."`, ""},
		{`,"title":"` + strings.Repeat("a", 257) + `"`, "title"},
		{`,"title":"two\nlines"`, "title"},
		{`,"title":"two\u2028lines"`, "title"},
		{`,"title":"two\u2029lines"`, "title"},
		{`,"title":" padded"`, "title"},
		{`,"title":"\ud800"`, "title"},
		{`,"title":""`, "title"},
		{`,"body":"` + strings.Repeat("a", 60001) + `"`, "body"},
		{`,"body":" \n"`, "body"},
		{`,"body":"\u001b[31mred"`, "body"},
		{many(32), ""},
		{many(33), "inputs"},
		{`,"inputs":{}`, "inputs"},
		{`,"inputs":["risk"]`, "inputs"},
		{`,"inputs":{"risk":"low","risk":"high"}`, "inputs"},
		{`,"inputs":{"Risk":"low"}`, "inputs"},
		{`,"inputs":{"title":"low"}`, "inputs"},
		{`,"inputs":{"risk":""}`, "inputs"},
		{`,"inputs":{"risk":null}`, "inputs"},
		{`,"inputs":{"risk":true}`, "inputs"},
		{`,"inputs":{"risk":["low",1]}`, "inputs"},
		{`,"inputs":{"risk":"\ud800"}`, "inputs"},
	} {
		for _, paths := range []string{`["note"]`, `[]`} {
			calls := 0
			got := Publish(t.Context(), func(_ context.Context, req PublishRequest) Response {
				calls++
				return Response{Version: 1, Outcome: Refused}
			}, 1, []byte(strings.Replace(args, `["note"]`, paths, 1)+tc.add+`}`))
			invalid := tc.field != "" || paths == "[]" // Without paths, no text has a use.
			if invalid != (got.Reason == InvalidValue) || invalid != (calls == 0) || (tc.field != "" && got.Field != tc.field) {
				t.Errorf("%.80q, paths %s: got %+v", tc.add, paths, got)
			}
		}
	}
}

func TestPublishEvidence(t *testing.T) {
	base, tip, commit := strings.Repeat("a", 40), strings.Repeat("e", 40), strings.Repeat("b", 40)
	snapshot := strings.Repeat("c", 64)
	for _, tc := range []struct {
		expected, paths, commit string
		repository              string
		pull                    int64
		want                    Outcome
	}{
		{tip, `["note"]`, commit, "sample", 7, OK},
		{tip, `["note"]`, commit, "", 0, OK},
		{tip, `["note"]`, commit, "sample", 0, Uncertain},
		{tip, `["note"]`, commit, "", 7, Uncertain},
		{tip, `["note"]`, commit, "Sample", 7, Uncertain},
		{tip, `["note"]`, commit, "sample", -1, Uncertain},
		{tip, `["note"]`, commit, "sample", 1 << 53, Uncertain},
		{"absent", `["note"]`, commit, "sample", 7, OK},
		{tip, `["note"]`, tip, "sample", 7, Uncertain},
		{tip, `[]`, tip, "sample", 7, OK}, // The commit was already published.
		{tip, `[]`, commit, "sample", 7, OK},
		{tip, `[]`, base, "sample", 7, Uncertain},
	} {
		data := Publication{Handle: "work-1", Base: base, ExpectedTip: tc.expected, Snapshot: snapshot,
			Commit: tc.commit, RemoteTip: tc.commit, Repository: tc.repository, PullRequest: tc.pull}
		for _, outcome := range []Outcome{OK, Uncertain} {
			got := Publish(t.Context(), func(context.Context, PublishRequest) Response {
				return Response{Version: 1, Outcome: outcome, Data: data}
			}, 1, []byte(`{"handle":"work-1","base":"`+base+`","expected_tip":"`+tc.expected+`","snapshot":"`+snapshot+`","paths":`+tc.paths+`}`))
			if want := (tc.want == OK); (got.Data == data) != want || (got.Outcome == OK) != (want && outcome == OK) {
				t.Errorf("%+v, %s: got %+v", tc, outcome, got)
			}
		}
	}
}

func TestPublishProblemsNameInputs(t *testing.T) {
	id, snapshot := strings.Repeat("a", 40), strings.Repeat("c", 64)
	got := Publish(t.Context(), func(context.Context, PublishRequest) Response {
		return Response{Version: 1, Outcome: Refused, Problems: &[]ProblemEntry{{"risk", "Needed."}, {"title", "Needed."}, {"/risk", "Needed."}}}
	}, 1, []byte(`{"handle":"work-1","base":"`+id+`","expected_tip":"`+id+`","snapshot":"`+snapshot+`","paths":["note"]}`))
	if want := []ProblemEntry{{"risk", "Needed."}, {"title", "Needed."}, {"", "Needed."}}; got.Problems == nil || !slices.Equal(*got.Problems, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestWorkspaceFields(t *testing.T) {
	id, snapshot := strings.Repeat("a", 40), strings.Repeat("c", 64)
	for _, op := range []struct {
		args map[string]any
		call func([]byte) Response
	}{
		{map[string]any{"repository": "sample", "base": id}, func(raw []byte) Response { return Prepare(t.Context(), nil, 1, raw) }},
		{map[string]any{"handle": "work-1"}, func(raw []byte) Response { return Preview(t.Context(), nil, 1, raw) }},
		{map[string]any{"handle": "work-1", "base": id, "expected_tip": id, "snapshot": snapshot, "paths": []string{"note"}},
			func(raw []byte) Response { return Publish(t.Context(), nil, 1, raw) }},
	} {
		for name := range op.args {
			for _, bad := range []any{nil, 1, "../synthetic-marker", []string{"../synthetic-marker"}, "missing"} {
				args, want := maps.Clone(op.args), InvalidValue
				if args[name] = bad; bad == "missing" {
					if name == "base" && len(op.args) == 2 {
						continue // Only prepare can omit it.
					}
					delete(args, name)
					want = MissingField
				}
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				if got := op.call(raw); got != (Response{Version: 1, Outcome: Invalid, Reason: want, Field: name}) {
					t.Errorf("%s: got %+v", raw, got)
				}
			}
		}
	}
}
