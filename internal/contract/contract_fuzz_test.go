package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// tokens counts JSON tokens, because a map keeps only the last repeated field.
func tokens(t *testing.T, args []byte) int {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(args))
	for n := 0; ; n++ {
		if _, err := d.Token(); err == io.EOF {
			return n
		} else if err != nil {
			t.Fatalf("accepted %q: %v", args, err)
		}
	}
}

// accepted requires the arguments to be one JSON object with exactly these fields.
func accepted(t *testing.T, args []byte, want map[string]any) {
	t.Helper()
	var got map[string]json.RawMessage
	same := func(raw json.RawMessage, b any) bool {
		a := reflect.New(reflect.TypeOf(b))
		return string(raw) != "null" && json.Unmarshal(raw, a.Interface()) == nil && a.Elem().Interface() == b
	}
	if err := json.Unmarshal(args, &got); err != nil || !maps.EqualFunc(got, want, same) {
		t.Fatalf("accepted %q as %v: %v", args, want, err)
	}
	if n := tokens(t, args); n != 2*len(want)+2 {
		t.Fatalf("accepted %q with %d tokens", args, n)
	}
}

// dispatched requires an invalid outcome exactly when the backend was not called.
func dispatched(t *testing.T, calls int, res Response) bool {
	t.Helper()
	if calls > 1 || (calls == 0) != (res.Outcome == Invalid) || res.Version != Version || res.Data != nil {
		t.Fatalf("%d calls returned %+v", calls, res)
	}
	return calls == 1
}

func FuzzRead(f *testing.F) {
	f.Add("lanes", []byte(`{}`))
	f.Add("status", []byte(`{"pull_request":1}`))
	f.Add("status", []byte(`{"pull_request":1,"pull\u005frequest":2}`))
	f.Add("wait_event", []byte(`{"timeout_ms":30000,"pull_request":2,"after":1}`))
	f.Add("wait_event", []byte(`{"pull_request":1,"after":null,"timeout_ms":1}`))
	f.Add("wait_event", []byte(`{"pull_request":1,"after":2,"timeout_ms":1}`))
	f.Add("ci_status", []byte(`{"pull_request":1} {}`))
	f.Add("status", []byte(`{"repository":"sample","pull_request":9007199254740991}`))
	f.Add("lanes", []byte(`{"repository":""}`))
	f.Add("status", []byte(`{"pull_request":9007199254740992}`))
	f.Add("wait_event", []byte(`{"pull_request":1,"after":9007199254740992,"timeout_ms":600000}`))
	f.Add("wait_event", []byte(`{"pull_request":1,"after":2,"timeout_ms":7200001}`))
	f.Add("wait_event", []byte(`{"pull_request":1,"after":0,"timeout_ms":1,"until":"settled"}`))
	f.Add("lanes", []byte(`{"repository":"Sample"}`))
	f.Fuzz(func(t *testing.T, op string, args []byte) {
		calls := 0
		var req Request
		res := Read(t.Context(), func(_ context.Context, r Request) Response {
			calls++
			req = r
			return Response{Version: Version, Outcome: Refused}
		}, Version, Operation(op), args)
		if !dispatched(t, calls, res) {
			return
		}
		want := map[string]any{}
		if req.Repository != "" {
			want["repository"] = req.Repository
			if !alias.MatchString(req.Repository) {
				t.Fatalf("unchecked value: %+v", req)
			}
		}
		switch req.Operation {
		case Lanes:
		case WaitEvent:
			want["after"], want["timeout_ms"] = req.After, req.TimeoutMS
			if req.After < 0 || req.After > 1<<53-1 || req.TimeoutMS < 1 || req.TimeoutMS > 7200000 {
				t.Fatalf("out of range: %+v", req)
			}
			if req.Until != "" {
				want["until"] = "settled"
			}
			fallthrough
		case Status, PublishRequirements, WorkflowStatus, CIStatus:
			want["pull_request"] = req.PullRequest
			if req.PullRequest < 1 || req.PullRequest > 1<<53-1 {
				t.Fatalf("out of range: %+v", req)
			}
		default:
			t.Fatalf("unknown operation reached the backend: %+v", req)
		}
		accepted(t, args, want)
	})
}

func FuzzWorkspace(f *testing.F) {
	f.Add([]byte(`{"repository":"example","base":"1111111111111111111111111111111111111111"}`))
	f.Add([]byte(`{"repository":"example"}`))
	f.Add([]byte(`{"handle":"workspace-1"}`))
	f.Add([]byte(`{"handle":"workspace-1","handle":"workspace-2"}`))
	f.Add([]byte(`{"handle":null}`))
	f.Fuzz(func(t *testing.T, args []byte) {
		refused := Response{Version: Version, Outcome: Refused}
		calls := 0
		var prepare PrepareRequest
		res := Prepare(t.Context(), func(_ context.Context, r PrepareRequest) Response {
			calls++
			prepare = r
			return refused
		}, Version, args)
		if dispatched(t, calls, res) {
			want := map[string]any{"repository": prepare.Repository}
			if prepare.Base != "" {
				want["base"] = prepare.Base
			}
			if !alias.MatchString(prepare.Repository) || prepare.Base != "" && !fullID.MatchString(prepare.Base) {
				t.Fatalf("unchecked value: %+v", prepare)
			}
			accepted(t, args, want)
		}

		calls = 0
		var preview PreviewRequest
		res = Preview(t.Context(), func(_ context.Context, r PreviewRequest) Response {
			calls++
			preview = r
			return refused
		}, Version, args)
		if dispatched(t, calls, res) {
			if !alias.MatchString(preview.Handle) {
				t.Fatalf("unchecked value: %+v", preview)
			}
			accepted(t, args, map[string]any{"handle": preview.Handle})
		}
	})
}

func FuzzPublish(f *testing.F) {
	id := strings.Repeat("a", 40)
	seed := func(paths string) {
		f.Add([]byte(`{"handle":"work-1","base":"` + id + `","expected_tip":"` + id +
			`","snapshot":"` + strings.Repeat("c", 64) + `","paths":` + paths + `}`))
	}
	seed(`["note","docs/note"]`)
	seed(`["note","note"]`)
	seed(`["\ud800"]`)
	seed(`["../note"]`)
	seed(`["note"],"paths":["other"]`)
	seed(`[]`)
	seed(`[],"title":"Fix"`)
	seed(`["note"],"title":"Fix","body":"One.\n\tTwo.","inputs":{"risk":"low","areas":["docs","code"]}`)
	seed(`["note"],"inputs":{"risk":"low","risk":"high"}`)
	seed(`["note"],"inputs":{"risk":{"a":"b"}}`)
	f.Fuzz(func(t *testing.T, args []byte) {
		calls := 0
		var req PublishRequest
		res := Publish(t.Context(), func(_ context.Context, r PublishRequest) Response {
			calls++
			req = r
			return Response{Version: Version, Outcome: Refused}
		}, Version, args)
		if !dispatched(t, calls, res) {
			return
		}
		paths := []any{}
		seen := map[string]bool{}
		for _, path := range req.Paths {
			if !validPath(path) || strings.ContainsRune(path, utf8.RuneError) || seen[path] {
				t.Fatalf("unchecked path: %+v", req)
			}
			seen[path] = true
			paths = append(paths, path)
		}
		if !utf8.Valid(args) || !alias.MatchString(req.Handle) || !fullID.MatchString(req.Base) ||
			(req.ExpectedTip != "absent" && (!fullID.MatchString(req.ExpectedTip) || len(req.Base) != len(req.ExpectedTip))) ||
			!fullID.MatchString(req.Snapshot) || len(req.Snapshot) != 64 {
			t.Fatalf("unchecked value: %+v", req)
		}
		var got map[string]any
		want := map[string]any{"handle": req.Handle, "base": req.Base, "expected_tip": req.ExpectedTip,
			"snapshot": req.Snapshot, "paths": paths}
		// Five names, four strings, two pairs of brackets and the paths.
		count := 13 + len(paths)
		for name, text := range map[string]string{"title": req.Title, "body": req.Body} {
			if text != "" {
				want[name] = text
				count += 2
			}
		}
		if req.Inputs != nil {
			want["inputs"] = req.Inputs
			count += 3
		}
		for _, value := range req.Inputs {
			count += 2
			if list, ok := value.([]any); ok {
				count += 1 + len(list)
			}
		}
		if len(paths) == 0 && len(want) != 5 {
			t.Fatalf("text without a commit: %+v", req)
		}
		if err := json.Unmarshal(args, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("accepted %q as %v: %v", args, want, err)
		}
		if n := tokens(t, args); n != count {
			t.Fatalf("accepted %q with %d tokens", args, n)
		}
	})
}
