package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Run the actual entry point in a child with the test binary's race instrumentation.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "observed" {
		runObserved()
		return
	}
	if len(os.Args) > 1 && slices.Contains([]string{"mcp", "read", "doctor", "backend", "run"}, os.Args[1]) {
		main()
		return
	}
	code := m.Run()
	cleanupBuiltBinaries()
	os.Exit(code)
}

type response struct {
	Method string          `json:"method"`
	Error  json.RawMessage `json:"error"`
	ID     int             `json:"id"`
	Result struct {
		Versions []string `json:"supportedVersions"`
		Protocol string   `json:"protocolVersion"`
		Tools    []struct {
			Input       schema `json:"inputSchema"`
			Output      schema `json:"outputSchema"`
			Name        string `json:"name"`
			Annotations struct {
				ReadOnly  bool  `json:"readOnlyHint"`
				OpenWorld *bool `json:"openWorldHint"`
			} `json:"annotations"`
		} `json:"tools"`
		IsError bool           `json:"isError"`
		Meta    map[string]any `json:"_meta"`
		Data    map[string]any `json:"structuredContent"`
	} `json:"result"`
}

const head = "0123456789abcdef0123456789abcdef01234567"
const pr = `{"pull_request":1}`
const wait = `{"pull_request":1,"after":0,"timeout_ms":100}`

var cases = map[string]struct{ args, want string }{
	"status":               {pr, `{"synthetic":true,"repository":"example","pull_request":1,"head":"` + head + `","conclusion":"success"}`},
	"lanes":                {"{}", `{"synthetic":true,"repositories":["example"],"lanes":[{"handle":"example","repository":"example","base":"89abcdef0123456789abcdef0123456789abcdef","created_at":"2026-01-01T00:00:00Z","holder":"none","unresolved":false,"pull_request":1,"head":"` + head + `"}]}`},
	"publish_requirements": {pr, `{"synthetic":true,"repository":"example","pull_request":1,"head":"` + head + `","required_checks":[{"name":"test"}]}`},
	"workflow_status":      {pr, `{"synthetic":true,"repository":"example","pull_request":1,"head":"` + head + `","state":"open","draft":false}`},
	"ci_status":            {pr, `{"synthetic":true,"repository":"example","pull_request":1,"head":"` + head + `","checks":[{"name":"test","run":1,"attempt":1,"conclusion":"success"}]}`},
	"wait_event":           {wait, `{"synthetic":true,"repository":"example","pull_request":1,"head":"` + head + `","run":1,"attempt":1,"cursor":1,"event":"ci_completed"}`},
}

func TestStdio(t *testing.T) {
	p := startPeer(t, "mcp", false)
	id := 1
	call := func(method, params string) response {
		t.Helper()
		id++
		if _, err := fmt.Fprintf(p.in, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", id, method, params); err != nil {
			t.Fatal(err)
		}
		return p.read(id, "")
	}
	tools := call("tools/list", "{}").Result.Tools
	if len(tools) != len(cases) {
		t.Fatalf("unexpected catalog: %+v", tools)
	}
	seen := map[string]bool{}
	for _, tool := range tools {
		if _, ok := cases[tool.Name]; !ok || seen[tool.Name] || !tool.Annotations.ReadOnly || tool.Annotations.OpenWorld == nil || !*tool.Annotations.OpenWorld {
			t.Fatalf("unexpected tool: %+v", tool)
		}
		seen[tool.Name] = true
	}
	testCall := func(name, args, want string) {
		t.Helper()
		r := call("tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args)).Result
		if want == "" {
			if !r.IsError || r.Data != nil {
				t.Errorf("expected tool error for %s %s: %+v", name, args, r)
			}
			return
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(want), &data); err != nil {
			t.Fatal(err)
		}
		if r.IsError || !reflect.DeepEqual(r.Data, data) {
			t.Errorf("%s %s: got %+v, want %s", name, args, r, want)
		}
	}
	for name, tc := range cases {
		for _, extra := range []string{`"command":"example"`, `"program":"example"`, `"credentials":"example"`, `"env":{}`, `"repo":"example"`} {
			if tc.args != "{}" {
				extra += ","
			}
			testCall(name, "{"+extra+tc.args[1:], "")
		}
		if name != "lanes" {
			testCall(name, "{}", "")
			for _, bad := range []string{`"1"`, "true", "null", "0", "-1", "1.5", "2"} {
				testCall(name, strings.Replace(tc.args, `"pull_request":1`, `"pull_request":`+bad, 1), "")
			}
		}
		testCall(name, tc.args, tc.want)
		named := strings.Replace(`{"repository":"example",`+tc.args[1:], ",}", "}", 1)
		testCall(name, named, tc.want)
		other := strings.Replace(named, "example", "other", 1) // Not visible to the caller.
		testCall(name, other, "")
		meta := call("tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, other)).Result.Meta
		for key, want := range map[string]string{"outcome": "refused", "reason": "not_found", "field": "repository"} {
			if got := meta["io.github.mikomiel/pr-guard-"+key]; got != want {
				t.Errorf("%s %s: %s is %v, want %s", name, other, key, got, want)
			}
		}
	}
	for _, args := range []string{pr, `{"pull_request":1,"timeout_ms":1}`, `{"pull_request":1,"after":0}`,
		`{"pull_request":1,"after":-1,"timeout_ms":1}`, `{"pull_request":1,"after":2,"timeout_ms":1}`,
		`{"pull_request":1,"after":1,"timeout_ms":0}`, `{"pull_request":1,"after":0,"timeout_ms":30001}`} {
		testCall("wait_event", args, "")
	}
	testCall("wait_event", `{"pull_request":1,"after":1,"timeout_ms":5}`, `{"synthetic":true,"repository":"example","pull_request":1,"head":"`+head+`","cursor":1,"event":"timeout"}`)
	testCall("wait_event", `{"pull_request":1,"after":0,"timeout_ms":5,"until":"settled"}`, `{"synthetic":true,"repository":"example","pull_request":1,"head":"`+head+`","cursor":0,"event":"timeout"}`)
	// A read never consumes the event, even after a timeout.
	testCall("wait_event", wait, cases["wait_event"].want)
}

func TestMCPProtocolRevisions(t *testing.T) {
	for _, rev := range []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"} {
		t.Run(rev, func(t *testing.T) {
			if rev == "2026-07-28" {
				p := startPeer(t, "mcp", true)
				p.send(3, "tools/list", nil)
				if got := p.read(3, "").Result.Tools; len(got) != len(cases) {
					t.Fatalf("tools: %d, want %d", len(got), len(cases))
				}
				p.send(4, "tools/call", map[string]any{"name": "status", "arguments": map[string]any{"pull_request": 1}})
				if r := p.read(4, "").Result; r.IsError || r.Data["conclusion"] != "success" {
					t.Fatalf("status: %+v", r)
				}
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			cmd := exec.CommandContext(ctx, os.Args[0], "mcp")
			in, err := cmd.StdinPipe()
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			out, err := cmd.StdoutPipe()
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				cancel()
				t.Fatal(err)
			}
			t.Cleanup(func() {
				in.Close()
				if err := cmd.Wait(); err != nil {
					t.Error(err)
				}
				cancel()
			})
			p := &peer{t: t, in: in, out: bufio.NewScanner(out)}
			p.send(1, "initialize", map[string]any{
				"protocolVersion": rev, "capabilities": map[string]any{},
				"clientInfo": map[string]string{"name": "example", "version": "1"},
			})
			if r := p.read(1, ""); r.Result.Protocol != rev {
				t.Fatalf("negotiated %q, want %q", r.Result.Protocol, rev)
			}
			p.send(0, "notifications/initialized", nil)
			p.send(2, "tools/list", nil)
			if got := p.read(2, "").Result.Tools; len(got) != len(cases) {
				t.Fatalf("tools: %d, want %d", len(got), len(cases))
			}
			p.send(3, "tools/call", map[string]any{"name": "status", "arguments": map[string]any{"pull_request": 1}})
			if r := p.read(3, "").Result; r.IsError || r.Data["conclusion"] != "success" {
				t.Fatalf("status: %+v", r)
			}
		})
	}
}
