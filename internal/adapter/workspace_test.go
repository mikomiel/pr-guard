//go:build unix

package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	workspaceData = `{"repository":"alpha","base":"` + exampleHead + `","handle":"work-1"}`
	locatedData   = `{"repository":"alpha","base":"` + exampleHead + `","handle":"work-1","path":"/srv/work-1"}`
	prepareArgs   = `{"repository":"alpha","base":"` + exampleHead + `"}`
	prepareReply  = `{"version":1,"outcome":"ok","data":` + locatedData + `}`
)

func callTool(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name, args string) (text, data string) {
	t.Helper()
	r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	if err != nil {
		t.Fatalf("%s %s: %v", name, args, err)
	}
	if r.IsError != (r.StructuredContent == nil) {
		t.Errorf("%s %s: %+v", name, args, r)
	}
	raw, _ := json.Marshal(r.StructuredContent)
	return r.Content[0].(*mcp.TextContent).Text, string(raw)
}

func TestWorkspaceInputSchemas(t *testing.T) {
	p, _ := testProgram(t, "exit 1")
	want := readInputConstraints()
	want["release_hold"] = map[string]inputConstraints{
		"hold": {Minimum: new(1.0), Maximum: new(9007199254740991.0)},
	}
	want["resolve"] = map[string]inputConstraints{
		"step": {Enum: []string{"complete", "abort"}},
	}
	checkInputConstraints(t, NewProgramServer(p), want)
}

func TestWorkspaceTools(t *testing.T) {
	report := strings.Replace(workspaceData, `{`, `{"snapshot":"`+otherHead+`","changes":[{"status":"R ","path":"b","from":"a"}],"requirements":[{"name":"CI / test","evidence":"missing"}],`, 1)
	claimed := strings.Replace(workspaceData, `{`, `{"lease_seconds":1800,"unresolved":true,"taken_over":true,`, 1)
	p, dir := testProgram(t, `cat > "$d/request"; case "$(cat "$d/request")" in
		*'"prepare"'*) echo '`+prepareReply+`';;
		*'"claim"'*) echo '{"version":1,"outcome":"ok","data":`+claimed+`}';;
		*'"preview"'*) echo '{"version":1,"outcome":"ok","data":`+report+`}';;
		*) echo '`+statusReply+`';; esac`)
	server := NewProgramServer(p)
	ctx, cs := connect(t, server)
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, tool := range list.Tools {
		if hints := tool.Annotations; tool.Name == "prepare" || tool.Name == "claim" || tool.Name == "preview" {
			found++
			if hints.ReadOnlyHint != (tool.Name == "preview") || hints.IdempotentHint != (tool.Name == "claim") || (tool.Name != "preview" && (hints.DestructiveHint == nil || *hints.DestructiveHint)) {
				t.Errorf("%s: %+v", tool.Name, hints)
			}
		}
	}
	if found != 3 || len(list.Tools) != 8+len(writeTools) { // resolve is there twice.
		t.Errorf("%d tools, %d for workspaces", len(list.Tools), found)
	}

	var sessions []string
	for _, tc := range []struct{ name, args, want string }{
		{"status", `{"pull_request":1}`, ""},
		{"prepare", prepareArgs, locatedData},
		{"prepare", `{"repository":"alpha"}`, locatedData},
		{"claim", `{"handle":"work-1"}`, claimed},
		{"preview", `{"handle":"work-1"}`, report},
	} {
		_, data := callTool(t, ctx, cs, tc.name, tc.args)
		var got, want any
		if tc.want != "" && (json.Unmarshal([]byte(data), &got) != nil || json.Unmarshal([]byte(tc.want), &want) != nil || !equalJSON(got, want)) {
			t.Errorf("%s: got %s, want %s", tc.name, data, tc.want)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "request"))
		if err != nil {
			t.Fatal(err)
		}
		var request struct{ Session string }
		json.Unmarshal(raw, &request)
		sessions = append(sessions, request.Session)
		if want := `{"version":1,"session":"` + sessions[0] + `","client":"example","operation":"` + tc.name + `","arguments":` + tc.args + `}`; len(sessions[0]) != 64 || string(raw) != want {
			t.Errorf("got request %s, want %s", raw, want)
		}
	}

	// The contract rejects these before the program starts.
	if err := os.Remove(filepath.Join(dir, "request")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, args, want string }{
		{"prepare", `{"base":"` + exampleHead + `"}`, "invalid_request: missing_field (repository)"},
		{"prepare", strings.Replace(prepareArgs, "{", `{"path":"synthetic-marker",`, 1), "invalid_request: unknown_field"},
		{"prepare", `{"repository":"alpha","base":"main"}`, "invalid_request: invalid_value (base)"},
		{"claim", `{"handle":"work-1","session":"synthetic-marker"}`, "invalid_request: unknown_field"},
		{"preview", `{"handle":"../work-1"}`, "invalid_request: invalid_value (handle)"},
		{"release_hold", `{"handle":"work-1","head":"` + exampleHead + `","hold":0}`, "invalid_request: invalid_value (hold)"},
		{"release_hold", `{"handle":"work-1","head":"` + exampleHead + `","hold":9007199254740992}`, "invalid_request: invalid_value (hold)"},
		{"resolve", `{"handle":"work-1","step":"other"}`, "invalid_request: invalid_value (step)"},
	} {
		if text, _ := callTool(t, ctx, cs, tc.name, tc.args); text != tc.want {
			t.Errorf("%s %s: got %q, want %q", tc.name, tc.args, text, tc.want)
		}
	}
	if exists(filepath.Join(dir, "request")) {
		t.Error("the program got an invalid request")
	}

	for ss := range server.Sessions() {
		p.End(ss)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "request"))
	if want := `{"version":1,"session":"` + sessions[0] + `","operation":"release","arguments":{}}`; string(raw) != want {
		t.Errorf("got request %s, want %s", raw, want)
	}
	if text, _ := callTool(t, ctx, cs, "prepare", prepareArgs); text != "refused: backend_unavailable" {
		t.Errorf("prepare after the release: %q", text)
	}
}

func equalJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestWorkspaceFailures(t *testing.T) {
	// A program that was written for the reads only.
	p, _ := testProgram(t, `case "$(cat)" in *'"status"'*) echo '`+statusReply+`';; *) echo '{"version":1,"outcome":"refused","reason":"backend_unavailable"}';; esac`)
	ctx, cs := connect(t, NewProgramServer(p))
	for _, tc := range []struct{ name, args string }{{"prepare", prepareArgs}, {"claim", `{"handle":"work-1"}`}, {"preview", `{"handle":"work-1"}`}} {
		if text, _ := callTool(t, ctx, cs, tc.name, tc.args); text != "refused: backend_unavailable" {
			t.Errorf("%s with an old program: %q", tc.name, text)
		}
	}
	for name, script := range map[string]string{
		"crash":           `kill -9 $$`,
		"other base":      `echo '` + strings.Replace(prepareReply, exampleHead, otherHead, 1) + `'`,
		"claims a cancel": `echo '{"version":1,"outcome":"canceled"}'`,
	} {
		p, _ := testProgram(t, script)
		ctx, cs := connect(t, NewProgramServer(p))
		if text, _ := callTool(t, ctx, cs, "prepare", prepareArgs); text != uncertainPrepare {
			t.Errorf("%s: %q", name, text)
		}
		if text, _ := callTool(t, ctx, cs, "claim", `{"handle":"work-1"}`); text != uncertainClaim {
			t.Errorf("%s: claim: %q", name, text)
		}
		if text, _ := callTool(t, ctx, cs, "preview", `{"handle":"work-1"}`); text != "uncertain" {
			t.Errorf("%s: preview: %q", name, text)
		}
	}
}

// Each connection has an adapter process of its own.
func TestClaimAfterReconnect(t *testing.T) {
	first, dir := testProgram(t, `r=$(cat); s=${r#*'"session":"'}; s=${s%%'"'*}; old=$(cat "$d/holder" 2>/dev/null)
		case "$r" in
		*'"prepare"'*) echo "$s" > "$d/holder"; echo '`+prepareReply+`';;
		*'"release"'*) echo none > "$d/holder"; echo '{"version":1,"outcome":"ok"}';;
		*) if [ "$old" != "$s" ] && [ "$old" != none ]; then echo '{"version":1,"outcome":"refused","reason":"held"}'; exit; fi
			echo "$s" > "$d/holder"; [ "$old" = "$s" ] && taken=false || taken=true
			echo '{"version":1,"outcome":"ok","data":{"lease_seconds":60,"unresolved":false,"taken_over":'$taken',`+workspaceData[1:]+`}';; esac`)
	second, err := NewProgram(t.Context(), first.path)
	if err != nil {
		t.Fatal(err)
	}
	server := NewProgramServer(first)
	ctx, old := connect(t, server)
	_, cs := connect(t, NewProgramServer(second))
	const args = `{"handle":"work-1"}`
	callTool(t, ctx, old, "prepare", prepareArgs)
	if _, data := callTool(t, ctx, old, "claim", args); !strings.Contains(data, `"taken_over":false`) {
		t.Errorf("claim by the holder: %s", data)
	}
	if text, _ := callTool(t, ctx, cs, "claim", args); text != "refused: held. "+refusedHints[contract.Held] {
		t.Errorf("claim before the first connection ends: %q", text)
	}
	for ss := range server.Sessions() {
		first.End(ss)
	}
	if text, data := callTool(t, ctx, cs, "claim", args); !strings.Contains(data, `"taken_over":true`) {
		t.Errorf("claim after a reconnect: %q in %s", text, dir)
	}
}

// A client gets everything that the backend says about a failure, in the text and
// in the metadata.
func TestFailureDetails(t *testing.T) {
	seen := contract.Publication{Handle: "work-1", Base: exampleHead, ExpectedTip: exampleHead, Snapshot: otherHead, Commit: exampleHead}
	problems := []contract.ProblemEntry{{Field: "paths", Message: "Add main.go."}, {Message: "A \"quoted\" rule."}}
	for name, tc := range map[string]struct {
		op   contract.Operation
		res  contract.Response
		text []string
		meta string
	}{
		"uncertain": {contract.OpPublish, contract.Response{Outcome: contract.Uncertain, Data: seen},
			[]string{uncertainPublish, `What the backend observed, as data: {"handle":"work-1","base":"` + exampleHead + `","expected_tip":"` + exampleHead + `","snapshot":"` + otherHead + `","commit":"` + exampleHead + `"}`},
			`{"` + outcomeKey + `":"uncertain","` + dataKey + `":{"handle":"work-1","base":"` + exampleHead + `","expected_tip":"` + exampleHead + `","snapshot":"` + otherHead + `","commit":"` + exampleHead + `"}}`},
		"uncertain prepare": {contract.OpPrepare, contract.Response{Outcome: contract.Uncertain}, []string{uncertainPrepare}, `{"` + outcomeKey + `":"uncertain"}`},
		"refused": {contract.OpPublish, contract.Response{Outcome: contract.Refused, Reason: contract.RequirementsNotMet, Problems: &problems},
			[]string{"refused: requirements_not_met", `Problems, as data from the backend: [{"field":"paths","message":"Add main.go."},{"message":"A \"quoted\" rule."}]`},
			`{"` + outcomeKey + `":"refused","` + reasonKey + `":"requirements_not_met","` + problemsKey + `":[{"field":"paths","message":"Add main.go."},{"message":"A \"quoted\" rule."}]}`},
	} {
		tools := map[string]operation{}
		s := mcp.NewServer(&mcp.Implementation{Name: "example", Version: "1"}, nil)
		addTool[previewInput, contract.Publication](s, tools, tc.op, "", nil,
			func(context.Context, *mcp.ServerSession, int, json.RawMessage) contract.Response { return tc.res })
		s.AddReceivingMiddleware(inputErrors(tools))
		ctx, cs := connect(t, s)
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: string(tc.op), Arguments: json.RawMessage(`{"handle":"work-1"}`)})
		if err != nil {
			t.Fatal(err)
		}
		var text []string
		for _, c := range r.Content {
			text = append(text, c.(*mcp.TextContent).Text)
		}
		var want any
		must(t, json.Unmarshal([]byte(tc.meta), &want))
		got := map[string]any{}
		for key, value := range r.Meta { // The SDK can add keys of its own.
			if strings.HasPrefix(key, "io.github.mikomiel/") {
				got[key] = value
			}
		}
		if !r.IsError || r.StructuredContent != nil || !slices.Equal(text, tc.text) || !equalJSON(got, want) {
			t.Errorf("%s: got %q, %v, want %q, %v", name, text, got, tc.text, want)
		}
	}
}

// Neither its caller nor a stop of the adapter ends a write that has started.
func TestWriteRunsToItsEnd(t *testing.T) {
	const script = `touch "$d/started"; sleep 0.4; echo '` + prepareReply + `'`
	prepare := contract.PrepareRequest{Version: 1, Repository: "alpha", Base: exampleHead}
	for _, name := range []string{"cancel", "stop", "unknown operation"} {
		p, dir := testProgram(t, script)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if name == "stop" {
			p.stop, ctx = ctx, t.Context()
		}
		write, read := make(chan contract.Outcome, 1), make(chan contract.Outcome, 1)
		go func() {
			if name == "unknown operation" { // Not known to be a read.
				write <- p.call(ctx, programRequest{Version: 1, Operation: "other"}, writeLimit).Outcome
				return
			}
			write <- p.prepare(ctx, Identity{}, prepare).Outcome
		}()
		go func() {
			read <- p.preview(ctx, Identity{}, contract.PreviewRequest{Version: 1, Handle: "work-1"}).Outcome
		}()
		eventually(t, "programs did not start", func() bool { return exists(filepath.Join(dir, "started")) && len(p.slots) == 2 })
		cancel()
		if got := <-read; got != contract.Canceled {
			t.Errorf("%s: preview %s", name, got)
		}
		if got := <-write; got != contract.OK && name != "unknown operation" || got == contract.Canceled {
			t.Errorf("%s: prepare %s", name, got)
		}
		if name == "stop" {
			if r := p.prepare(t.Context(), Identity{}, prepare); r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable {
				t.Errorf("prepare after the stop: %+v", r)
			}
		}
	}
}

// The built-in backend must answer before the adapter stops it, also if its own
// budget ends during a read of the remote branch.
func TestBackendAnswersInsideTheWriteLimit(t *testing.T) {
	for _, op := range []contract.Operation{contract.OpPrepare, contract.OpClaim, contract.OpPublish} {
		if limit := timeLimit(op, 0); limit-config.WriteLimit < config.ReadLimit {
			t.Errorf("%s: the budget %v is not below the limit %v", op, config.WriteLimit, limit)
		}
	}
}

func TestWriteLimits(t *testing.T) {
	p, dir := testProgram(t, `echo $$ > "$d/pid"; exec sleep 30`)
	args := prepareInput{Repository: "alpha", Base: exampleHead}
	start := time.Now()
	r := p.call(t.Context(), programRequest{Version: 1, Operation: contract.OpPrepare, Arguments: args}, 300*time.Millisecond)
	if took := time.Since(start); r.Outcome != contract.Uncertain || took > 10*time.Second {
		t.Errorf("after the time limit: %+v in %s", r, took)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Errorf("the program still runs: %v", err)
	}

	// A publication that reached its limit is uncertain, and nothing repeats it.
	p, dir = testProgram(t, `echo run >> "$d/runs"; exec sleep 30`)
	r = p.call(t.Context(), programRequest{Version: 1, Operation: contract.OpPublish}, 300*time.Millisecond)
	if runs, err := os.ReadFile(filepath.Join(dir, "runs")); err != nil || r.Outcome != contract.Uncertain || string(runs) != "run\n" {
		t.Errorf("publish after the time limit: %+v, runs %q, %v", r, runs, err)
	}

	p, dir = testProgram(t, `touch "$d/started"`)
	for range cap(p.slots) {
		p.slots <- struct{}{}
	}
	r = p.prepare(t.Context(), Identity{}, contract.PrepareRequest{Version: 1, Repository: "alpha", Base: exampleHead})
	if r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable || exists(filepath.Join(dir, "started")) {
		t.Errorf("without a free slot: %+v", r)
	}
}

func TestDrainWaitsForReplies(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout; r.Close(); w.Close() }()

	p, _ := testProgram(t, "")
	stop, cancel := context.WithCancel(t.Context())
	cancel()
	p.stop = stop
	p.replies.Store(1)
	start, done := time.Now(), make(chan time.Duration, 1)
	go func() { p.Drain(); done <- time.Since(start) }()
	select {
	case took := <-done:
		t.Fatalf("Drain returned after %s, before the reply was written", took)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := (replyWriter{p}).Write([]byte(`{"result":{"_meta":{"` + outcomeKey + `":"ok"}}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if took := <-done; took >= replyGrace {
		t.Errorf("Drain returned only after %s", took)
	}
}
