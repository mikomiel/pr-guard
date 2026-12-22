package contract

import (
	"context"
	"strings"
	"testing"
)

func TestPrepareValidation(t *testing.T) {
	never := func(context.Context, PrepareRequest) Response {
		t.Fatal("unexpected dispatch")
		return Response{}
	}
	base := strings.Repeat("a", 40)
	args := `{"repository":"sample","base":"` + base + `"}`
	for _, invalid := range []string{
		`{}`, `{"base":"` + base + `"}`, `{"repository":"sample"}`,
		args + `{}`, args[:len(args)-1] + `,"owner":"other"}`,
		args[:len(args)-1] + `,"handle":"mine"}`, args[:len(args)-1] + `,"path":"here"}`,
		args[:len(args)-1] + `,"command":"other"}`,
		args[:len(args)-1] + `,"b\u0061se":"` + base + `"}`,
		strings.Replace(args, "sample", "../other", 1), strings.Replace(args, "sample", "/sample", 1),
		strings.Replace(args, "repository", "Repository", 1), strings.Replace(args, base, "main", 1),
		strings.Replace(args, base, base[:39], 1), strings.Replace(args, base, strings.Repeat("z", 40), 1),
		strings.Replace(args, `"sample"`, "null", 1), strings.Replace(args, `"sample"`, "1", 1),
	} {
		if got := Prepare(t.Context(), never, 1, []byte(invalid)); got.Outcome != Invalid || got.Data != nil {
			t.Errorf("%s: %+v", invalid, got)
		}
	}
	if got := Prepare(t.Context(), never, 2, []byte(args)); got.Outcome != Invalid || got.Version != 2 {
		t.Fatal(got)
	}
	if got := Read(t.Context(), nil, 1, "prepare", []byte(args)); got.Outcome != Invalid {
		t.Fatal("prepare accepted as a read")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := Prepare(ctx, never, 1, []byte(args)); got.Outcome != Canceled {
		t.Fatal(got)
	}
	if got := Prepare(t.Context(), nil, 1, []byte(args)); got.Outcome != Refused {
		t.Fatal(got)
	}
}

func TestPrepareOnce(t *testing.T) {
	base := strings.Repeat("b", 64)
	args := []byte(`{"base":"` + base + `","repository":"sample"}`)
	ok := Workspace{Repository: "sample", Base: base, Handle: "work-1"}
	for _, tc := range []struct {
		reply Response
		want  Outcome
	}{
		{Response{1, OK, ok}, OK},
		{Response{1, Refused, nil}, Refused},
		{Response{}, Uncertain},
		{Response{2, OK, ok}, Uncertain},
		{Response{1, Refused, ok}, Uncertain},
		{Response{1, Uncertain, ok}, Uncertain},
		{Response{1, OK, fixture{"prepare"}}, Uncertain},
		{Response{1, OK, Workspace{"other", base, "work-1"}}, Uncertain},
		{Response{1, OK, Workspace{"sample", base[:40], "work-1"}}, Uncertain},
		{Response{1, OK, Workspace{"sample", base, "../work"}}, Uncertain},
	} {
		calls := 0
		got := Prepare(t.Context(), func(_ context.Context, req PrepareRequest) Response {
			calls++
			if req.Version != 1 || req.Repository != "sample" || req.Base != base {
				t.Fatal(req)
			}
			return tc.reply
		}, 1, args)
		if calls != 1 || got.Version != 1 || got.Outcome != tc.want || (tc.want == OK && got.Data != ok) || (tc.want != OK && got.Data != nil) {
			t.Errorf("reply %+v: got %+v after %d calls", tc.reply, got, calls)
		}
	}
}
