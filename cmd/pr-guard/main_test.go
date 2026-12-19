package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Run the actual entry point in a child with the test binary's race instrumentation.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "mcp" {
		main()
		return
	}
	os.Exit(m.Run())
}

type response struct {
	ID     int `json:"id"`
	Result struct {
		Protocol string `json:"protocolVersion"`
		Tools    []struct {
			Name        string `json:"name"`
			Annotations struct {
				ReadOnly  bool  `json:"readOnlyHint"`
				OpenWorld *bool `json:"openWorldHint"`
			} `json:"annotations"`
		} `json:"tools"`
		IsError bool           `json:"isError"`
		Data    map[string]any `json:"structuredContent"`
	} `json:"result"`
}

func TestStdio(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "mcp")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	scanner := bufio.NewScanner(out)
	id := 0
	call := func(method, params string) response {
		t.Helper()
		id++
		if _, err := fmt.Fprintf(in, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", id, method, params); err != nil {
			t.Fatal(err)
		}
		if !scanner.Scan() {
			t.Fatalf("no reply to %s: %v", method, scanner.Err())
		}
		var reply response
		if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil || reply.ID != id {
			t.Fatalf("unexpected stdout: %s", scanner.Text())
		}
		return reply
	}
	init := call("initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"example","version":"1"}}`)
	if init.Result.Protocol != "2025-06-18" {
		t.Fatalf("initialize: %+v", init)
	}
	if _, err := fmt.Fprintln(in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); err != nil {
		t.Fatal(err)
	}
	tools := call("tools/list", "{}").Result.Tools
	const head = "0123456789abcdef0123456789abcdef01234567"
	const pr = `{"pull_request":1}`
	const wait = `{"pull_request":1,"after":0,"timeout_ms":100}`
	cases := map[string]struct{ args, want string }{
		"status":               {pr, `{"synthetic":true,"pull_request":1,"head":"` + head + `","check":"success"}`},
		"lanes":                {"{}", `{"synthetic":true,"lanes":[{"lane":"example","pull_request":1,"head":"` + head + `"}]}`},
		"publish_requirements": {pr, `{"synthetic":true,"pull_request":1,"head":"` + head + `","required_checks":["test"]}`},
		"workflow_status":      {pr, `{"synthetic":true,"pull_request":1,"head":"` + head + `","state":"open","draft":false}`},
		"ci_status":            {pr, `{"synthetic":true,"pull_request":1,"head":"` + head + `","run":1,"attempt":1,"check":"test","conclusion":"success"}`},
		"wait_event":           {wait, `{"synthetic":true,"pull_request":1,"head":"` + head + `","run":1,"attempt":1,"cursor":1,"event":"ci_completed"}`},
	}
	if len(tools) != len(cases) {
		t.Fatalf("unexpected catalog: %+v", tools)
	}
	seen := map[string]bool{}
	for _, tool := range tools {
		if _, ok := cases[tool.Name]; !ok || seen[tool.Name] || !tool.Annotations.ReadOnly || tool.Annotations.OpenWorld == nil || *tool.Annotations.OpenWorld {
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
		for _, extra := range []string{`"command":"example"`, `"program":"example"`, `"credentials":"example"`, `"env":{}`, `"repository":"other"`} {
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
	}
	for _, args := range []string{pr, `{"pull_request":1,"timeout_ms":1}`, `{"pull_request":1,"after":0}`,
		`{"pull_request":1,"after":-1,"timeout_ms":1}`, `{"pull_request":1,"after":2,"timeout_ms":1}`,
		`{"pull_request":1,"after":1,"timeout_ms":0}`, `{"pull_request":1,"after":0,"timeout_ms":30001}`} {
		testCall("wait_event", args, "")
	}
	testCall("wait_event", `{"pull_request":1,"after":1,"timeout_ms":5}`, `{"synthetic":true,"pull_request":1,"head":"`+head+`","run":1,"attempt":1,"cursor":1,"event":"timeout"}`)
	// A read never consumes the event, even after a timeout.
	testCall("wait_event", wait, cases["wait_event"].want)
}
