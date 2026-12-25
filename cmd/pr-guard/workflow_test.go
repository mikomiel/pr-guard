//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestBuiltWorkflow takes the built pr-guard and the built example backend
// through one workflow over MCP stdio. It shows that the steps work together:
// which requests reach the backend, with which session, and what the client gets.
// The example keeps no state and answers per handle, so this shows no effect of a
// write: not that a repeat publishes once, that a lease moves, that a merge is
// real or that a hold or a retirement stays. internal/sandbox has tests of the
// ownership and publication rules.
func TestBuiltWorkflow(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", dir+"/", ".", "../../examples/backend").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	// For the workflow only: a build with an empty cache can take long.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	// Between pr-guard and the example: record every request and lose the reply
	// of the first publish, after the example has answered it.
	wrapper, requests := filepath.Join(dir, "wrapper"), filepath.Join(dir, "requests")
	script := fmt.Sprintf(`#!/bin/sh
request=$(cat)
printf '%%s\n' "$request" >>'%[1]s/requests'
reply=$(printf '%%s' "$request" | '%[1]s/backend') || exit
case $request in
*'"operation":"publish"'*) mkdir '%[1]s/lost' 2>/dev/null && exit 1 ;;
esac
printf '%%s\n' "$reply"
`, dir)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(dir, "pr-guard")
	connect := func() *mcp.ClientSession {
		t.Helper()
		cmd := exec.CommandContext(ctx, program, "mcp", "--backend", wrapper)
		cmd.Stderr = os.Stderr
		client := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil)
		cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		return cs
	}
	call := func(cs *mcp.ClientSession, tool, outcome string, args any) map[string]any {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil || res.Meta["io.github.mikomiel/pr-guard-outcome"] != outcome {
			t.Fatalf("%s: got %+v, %v, want %s", tool, res, err, outcome)
		}
		data, _ := res.StructuredContent.(map[string]any)
		return data
	}
	has := func(data map[string]any, want string, fields ...string) {
		t.Helper()
		var got []any
		for _, f := range fields {
			got = append(got, data[f])
		}
		if s := fmt.Sprintln(got...); s != want+"\n" {
			t.Fatalf("%v: got %q, want %q in %v", fields, s, want, data)
		}
	}
	type m = map[string]any

	// Each read gives the same data on the command line and over MCP. Only the
	// holder in lanes differs: a command line call has no session.
	first := connect()
	const pull = `{"repository":"sample","pull_request":7}`
	for _, read := range [][2]string{
		{"lanes", `{}`}, {"status", pull}, {"publish_requirements", pull}, {"workflow_status", pull}, {"ci_status", pull},
		{"wait_event", `{"pull_request":7,"after":0,"timeout_ms":1}`},
	} {
		data := call(first, read[0], "ok", json.RawMessage(read[1]))
		cmd := exec.CommandContext(ctx, program, "read", "--backend", wrapper, read[0])
		cmd.Stdin = strings.NewReader(read[1])
		out, err := cmd.Output()
		var cli struct {
			Outcome string
			Data    m
		}
		if err != nil || json.Unmarshal(out, &cli) != nil || cli.Outcome != "ok" {
			t.Fatalf("read %s: %s, %v", read[0], out, err)
		}
		if lanes, ok := data["lanes"].([]any); ok {
			for _, lane := range lanes {
				has(lane.(m), "self", "holder")
				lane.(m)["holder"] = "none"
			}
		}
		want, _ := json.Marshal(data)
		if got, _ := json.Marshal(cli.Data); string(got) != string(want) {
			t.Errorf("read %s: command line %s, MCP %s", read[0], got, want)
		}
	}

	// prepare and preview, then publish what the preview reports.
	handle := call(first, "prepare", "ok", m{"repository": "sample"})["handle"]
	report := call(first, "preview", "ok", m{"handle": handle})
	var paths []any
	for _, change := range report["changes"].([]any) {
		paths = append(paths, change.(m)["path"])
		if from := change.(m)["from"]; from != nil {
			paths = append(paths, from)
		}
	}
	publication := m{"handle": handle, "base": report["base"], "expected_tip": report["tip"],
		"snapshot": report["snapshot"], "paths": paths, "title": "Example", "inputs": m{"risk": "None."}}
	// The reply is lost. The request list at the end shows that only the client
	// repeats it.
	call(first, "publish", "uncertain", publication)
	has(call(first, "publish", "ok", publication), fmt.Sprint(handle, " 8"), "handle", "pull_request")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	// A new process is a new session, and claims the workspace for it.
	second := connect()
	lanes := call(second, "lanes", "ok", m{})["lanes"].([]any)
	has(call(second, "claim", "ok", m{"handle": handle}), fmt.Sprint(handle), "handle")
	// The conflict is not in the published workspace: the example has one fixed
	// workspace with a merge.
	const merging = "sample-3"
	has(call(second, "claim", "ok", m{"handle": merging}), "true", "unresolved")
	has(call(second, "refresh", "ok", m{"handle": merging}), "resolving [main.go logo.png]", "state", "paths")
	has(call(second, "resolve", "ok", m{"handle": merging, "step": "complete", "keep": []string{"logo.png"}}), "updated", "state")
	// The example can hold only sample-1, the workspace that lanes shows with a
	// pull request. It does not remember the publication above.
	published := lanes[0].(m)
	has(call(second, "hold", "ok", m{"handle": published["handle"], "head": published["head"], "reason": "Example."}),
		"sample-1 5", "handle", "hold")
	// The snapshot of the preview gives up the unfinished work.
	retired := call(second, "retire", "ok", m{"handle": handle, "discard": report["snapshot"]})
	if kept, _ := retired["kept"].([]any); retired["handle"] != handle || len(kept) != 1 {
		t.Fatalf("retire: %v", retired)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}

	// Every request that reached the backend, in order. release tells it that a
	// connection has ended. A command line read has no session.
	raw, err := os.ReadFile(requests)
	if err != nil {
		t.Fatal(err)
	}
	var got, sessions []string
	for line := range strings.Lines(string(raw)) {
		var r struct{ Session, Operation string }
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.Session != "" && !slices.Contains(sessions, r.Session) {
			sessions = append(sessions, r.Session)
		}
		got = append(got, fmt.Sprint(slices.Index(sessions, r.Session)+1, " ", r.Operation))
	}
	want := []string{
		"1 lanes", "0 lanes", "1 status", "0 status", "1 publish_requirements", "0 publish_requirements",
		"1 workflow_status", "0 workflow_status", "1 ci_status", "0 ci_status", "1 wait_event", "0 wait_event",
		"1 prepare", "1 preview", "1 publish", "1 publish", "1 release",
		"2 lanes", "2 claim", "2 claim", "2 refresh", "2 resolve", "2 hold", "2 retire", "2 release",
	}
	if !slices.Equal(got, want) {
		t.Errorf("requests by session: got %q, want %q", got, want)
	}
}
