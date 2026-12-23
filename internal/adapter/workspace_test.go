//go:build unix

package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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

func TestWorkspaceTools(t *testing.T) {
	report := strings.Replace(workspaceData, `{`, `{"snapshot":"`+otherHead+`","changes":[{"status":"R ","path":"b","from":"a"}],"requirements":[{"name":"CI / test","evidence":"missing"}],`, 1)
	p, dir := testProgram(t, `cat > "$d/request"; case "$(cat "$d/request")" in
		*'"prepare"'*) echo '`+prepareReply+`';;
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
		if hints := tool.Annotations; tool.Name == "prepare" || tool.Name == "preview" {
			found++
			if hints.ReadOnlyHint != (tool.Name == "preview") || hints.IdempotentHint || (tool.Name == "prepare" && (hints.DestructiveHint == nil || *hints.DestructiveHint)) {
				t.Errorf("%s: %+v", tool.Name, hints)
			}
		}
	}
	if found != 2 || len(list.Tools) != 8 {
		t.Errorf("%d tools, %d for workspaces", len(list.Tools), found)
	}

	var sessions []string
	for _, tc := range []struct{ name, args, want string }{
		{"status", `{"pull_request":1}`, ""},
		{"prepare", prepareArgs, locatedData},
		{"prepare", `{"repository":"alpha"}`, locatedData},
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
		if want := `{"version":1,"session":"` + sessions[0] + `","operation":"` + tc.name + `","arguments":` + tc.args + `}`; len(sessions[0]) != 64 || string(raw) != want {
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
		{"preview", `{"handle":"../work-1"}`, "invalid_request: invalid_value (handle)"},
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
	for _, tc := range []struct{ name, args string }{{"prepare", prepareArgs}, {"preview", `{"handle":"work-1"}`}} {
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
		if text, _ := callTool(t, ctx, cs, "preview", `{"handle":"work-1"}`); text != "uncertain" {
			t.Errorf("%s: preview: %q", name, text)
		}
	}
}

// Neither its caller nor a stop of the adapter ends a write that has started.
func TestWriteRunsToItsEnd(t *testing.T) {
	const script = `touch "$d/started"; sleep 0.4; echo '` + prepareReply + `'`
	prepare := contract.PrepareRequest{Version: 1, Repository: "alpha", Base: exampleHead}
	for _, name := range []string{"cancel", "stop"} {
		p, dir := testProgram(t, script)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if name == "stop" {
			p.stop, ctx = ctx, t.Context()
		}
		write, read := make(chan contract.Outcome, 1), make(chan contract.Outcome, 1)
		go func() { write <- p.prepare(ctx, Identity{}, prepare).Outcome }()
		go func() {
			read <- p.preview(ctx, Identity{}, contract.PreviewRequest{Version: 1, Handle: "work-1"}).Outcome
		}()
		eventually(t, "programs did not start", func() bool { return exists(filepath.Join(dir, "started")) && len(p.slots) == 2 })
		cancel()
		if got := <-read; got != contract.Canceled {
			t.Errorf("%s: preview %s", name, got)
		}
		if got := <-write; got != contract.OK {
			t.Errorf("%s: prepare %s", name, got)
		}
		if name == "stop" {
			if r := p.prepare(t.Context(), Identity{}, prepare); r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable {
				t.Errorf("prepare after the stop: %+v", r)
			}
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
