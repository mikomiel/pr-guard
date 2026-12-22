package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDocumentedRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: exec.CommandContext(ctx, os.Args[0], "mcp")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	const args = `{"pull_request":1}`
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "status", Arguments: json.RawMessage(args)})
	if err != nil || result.IsError {
		t.Fatalf("MCP: %+v, %v", result, err)
	}
	var stdout, stderr bytes.Buffer
	code := runCLI(ctx, []string{"read", "status"}, strings.NewReader(args+"\n"), &stdout, &stderr, adapter.Example)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("CLI: exit %d, stderr %q", code, stderr.String())
	}
	var got any
	d := json.NewDecoder(&stdout)
	d.UseNumber()
	want := map[string]any{"version": json.Number("1"), "outcome": "ok", "data": result.StructuredContent}
	if err := d.Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("CLI: %+v, %v, want %+v", got, err, want)
	}
}

func TestToolListing(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: exec.CommandContext(ctx, os.Args[0], "mcp")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != len(cases) {
		t.Fatalf("MCP: %+v, %v", list, err)
	}
	for _, tool := range list.Tools {
		if !knownRead(contract.Operation(tool.Name)) {
			t.Errorf("read rejects %s", tool.Name)
		}
	}
	raw, err := json.Marshal(map[string]any{"contract_version": 1, "tools": list.Tools})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runCLI(ctx, []string{"tools"}, nil, &stdout, &stderr, nil); code != 0 || stderr.Len() != 0 {
		t.Fatalf("CLI: exit %d, stderr %q", code, stderr.String())
	}
	var got, want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("CLI: %s, %v, want %s", stdout.String(), err, raw)
	}
}
