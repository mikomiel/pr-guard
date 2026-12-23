package contract

import (
	"context"
	"encoding/json"
	"maps"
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
		strings.Replace(args, `"note"`, ``, 1), strings.Replace(args, `"note"`, `"a","a"`, 1),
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
