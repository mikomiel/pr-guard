package contract

import (
	"context"
	"strings"
	"testing"
)

func TestPublishContract(t *testing.T) {
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	snapshot := strings.Repeat("c", 64)
	args := `{"handle":"work-1","base":"` + base + `","expected_tip":"` + base + `","snapshot":"` + snapshot + `","paths":["note"]}`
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
	if got := Publish(t.Context(), never, 2, []byte(args)); got.Outcome != Invalid || got.Version != 2 {
		t.Fatal(got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := Publish(ctx, never, 1, []byte(args)); got.Outcome != Canceled {
		t.Fatal(got)
	}
	local := Publication{Handle: "work-1", Base: base, ExpectedTip: base, Snapshot: snapshot, Commit: head}
	pushed := local
	pushed.RemoteTip = head
	wrong := pushed
	wrong.Snapshot = strings.Repeat("d", 64)
	for _, tc := range []struct {
		reply Response
		want  Outcome
		data  Payload
	}{
		{Response{1, OK, pushed}, OK, pushed},
		{Response{1, Uncertain, local}, Uncertain, local},
		{Response{1, Uncertain, pushed}, Uncertain, pushed},
		{Response{1, OK, local}, Uncertain, nil},
		{Response{1, OK, wrong}, Uncertain, nil},
		{Response{2, OK, pushed}, Uncertain, nil},
		{Response{1, Refused, local}, Uncertain, nil},
		{Response{}, Uncertain, nil},
	} {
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
