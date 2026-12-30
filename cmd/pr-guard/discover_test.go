package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHelp(t *testing.T) {
	for _, arg := range []string{"help", "--help", "-h", "read --help", "read -h", "doctor --help", "doctor -h",
		"version --help", "skill --help", "install-skill --help", "check-update --help", "update --help", "tools --help", "mcp --help", "mcp -h", "backend --help", "run --help", "config --help", "config check --help", "config init --help"} {
		var out, diag bytes.Buffer
		if code := runCLI(t.Context(), strings.Fields(arg), nil, &out, &diag, nil); code != 0 || out.String() != usage || diag.Len() != 0 {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", arg, code, out.String(), diag.String())
		}
	}
	server, err := inspect(t.Context(), adapter.NewServer())
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range server.tools {
		if !strings.Contains(usage, tool.Name) {
			t.Errorf("usage omits the read %s", tool.Name)
		}
	}
	if !strings.Contains(usage, "With --backend, mcp also offers workspace tools. Most of them change things.") {
		t.Error("usage speaks only of reads")
	}
	if !strings.Contains(usage, "1 MCP session failed (mcp only)") {
		t.Error("usage omits the exit code of a failed MCP session")
	}
	r, w := io.Pipe()
	r.Close()
	if code := runCLI(t.Context(), []string{"help"}, nil, w, io.Discard, nil); code != 4 {
		t.Errorf("output failure: exit %d", code)
	}
}

func TestUnknownCommand(t *testing.T) {
	var out, diag bytes.Buffer
	code := runCLI(t.Context(), []string{"synthetic-marker"}, nil, &out, &diag, nil)
	if code != 2 || out.String() != "{\"outcome\":\"invalid_request\"}\n" ||
		!strings.Contains(diag.String(), "unknown command") || strings.Contains(diag.String(), "synthetic-marker") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
	}
	diag.Reset()
	// A known command with extra arguments is a different problem.
	if code := runCLI(t.Context(), []string{"mcp", "extra"}, nil, io.Discard, &diag, nil); code != 2 || diag.String() != "pr-guard: unexpected argument"+helpHint+"\n" {
		t.Errorf("exit %d, stderr %q", code, diag.String())
	}
}

func TestVersionFlagAlias(t *testing.T) {
	var vOut, vDiag, fOut, fDiag bytes.Buffer
	vCode := runCLI(t.Context(), []string{"version"}, nil, &vOut, &vDiag, nil)
	fCode := runCLI(t.Context(), []string{"--version"}, nil, &fOut, &fDiag, nil)
	if vCode != 0 || fCode != vCode || fOut.String() != vOut.String() || fDiag.String() != vDiag.String() || fDiag.Len() != 0 {
		t.Fatalf("--version mismatch: version=(%d,%q,%q) --version=(%d,%q,%q)", vCode, vOut.String(), vDiag.String(), fCode, fOut.String(), fDiag.String())
	}
	var eOut, eDiag bytes.Buffer
	if code := runCLI(t.Context(), []string{"--version", "extra"}, nil, &eOut, &eDiag, nil); code != 2 || eOut.String() != "{\"outcome\":\"invalid_request\"}\n" || eDiag.String() != "pr-guard: unexpected argument"+helpHint+"\n" {
		t.Fatalf("--version extra: exit %d, stdout %q, stderr %q", code, eOut.String(), eDiag.String())
	}
	var rOut, rDiag bytes.Buffer
	if code := runCLI(t.Context(), []string{"read", "--version", "1", "lanes"}, strings.NewReader("{}"), &rOut, &rDiag, adapter.Example); code != 0 || !strings.Contains(rOut.String(), `"outcome":"ok"`) || rDiag.Len() != 0 {
		t.Fatalf("read --version 1 lanes: exit %d, stdout %q, stderr %q", code, rOut.String(), rDiag.String())
	}
}

func TestUnknownOperationSkipsInput(t *testing.T) {
	// A terminal keeps stdin open. Reading it would block.
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if code := runCLI(ctx, []string{"read", "other"}, r, io.Discard, io.Discard, adapter.Example); code != 2 {
		t.Errorf("exit %d", code)
	}
}

func TestDoctorReport(t *testing.T) {
	var out, diag bytes.Buffer
	code := runCLI(t.Context(), []string{"doctor"}, nil, &out, &diag, adapter.Example)
	var got struct {
		Build     string            `json:"build_version"`
		Go        string            `json:"go_version"`
		Contract  int               `json:"contract_version"`
		Protocols []string          `json:"mcp_protocol_versions"`
		Backend   string            `json:"backend"`
		Note      string            `json:"note"`
		Checks    map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || code != 0 || diag.Len() != 0 {
		t.Fatalf("exit %d, %v, stderr %q", code, err, diag.String())
	}
	// These are the two revisions that the session tests exercise.
	if got.Build != "dev" || got.Go != runtime.Version() || got.Contract != contract.Version ||
		!slices.Contains(got.Protocols, "2025-06-18") || !slices.Contains(got.Protocols, "2026-07-28") ||
		got.Backend != "synthetic" || !strings.Contains(got.Note, "synthetic") ||
		len(got.Checks) != 2 || got.Checks["mcp_server"] != "ok" || got.Checks["backend_read"] != "ok" {
		t.Fatalf("unexpected report: %s", out.String())
	}
}

func TestDoctorFailures(t *testing.T) {
	d := doctor(t.Context(), adapter.NewServer(), nil, false)
	if d.Outcome != contract.Refused || d.Backend != "none" || d.Note != "" ||
		d.Checks["mcp_server"] != contract.OK || d.Checks["backend_read"] != contract.Refused {
		t.Errorf("no backend: %+v", d)
	}
	empty := mcp.NewServer(&mcp.Implementation{Name: "example", Version: "1"}, nil)
	d = doctor(t.Context(), empty, adapter.Example, false)
	if d.Outcome != contract.Uncertain || d.Data != nil ||
		d.Checks["mcp_server"] != contract.Uncertain || d.Checks["backend_read"] != contract.OK {
		t.Errorf("empty server: %+v", d)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, command := range []string{"doctor", "tools"} {
		if code := runCLI(ctx, []string{command}, nil, io.Discard, io.Discard, adapter.Example); code != 130 {
			t.Errorf("canceled %s: exit %d", command, code)
		}
	}
	for _, args := range [][]string{{"doctor", "--probe"}, {"doctor", "--probe=true"}, {"doctor", "--probe", "--probe"}} {
		var out, diag bytes.Buffer
		if code := runCLI(t.Context(), args, nil, &out, &diag, adapter.Example); code != 2 || !strings.Contains(out.String(), `"outcome":"invalid_request"`) {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out.String(), diag.String())
		}
	}
}
