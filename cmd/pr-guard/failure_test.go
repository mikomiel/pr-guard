//go:build unix

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/adapter"
)

const failure = `pr-guard: backend failed: operation=%s cause=exit_status status=3 duration_ms=[0-9]+\n`

func failureLine(operation string) string { return strings.Replace(failure, "%s", operation, 1) }

// The line goes to stderr. Stdout and the exit code stay as they were.
func TestBackendFailureLine(t *testing.T) {
	path, _ := script(t, `printf synthetic-marker >&2; echo synthetic-marker; exit 3`)
	for _, tc := range []struct {
		args      []string
		out, diag string
	}{
		{[]string{"read", "--backend", path, "status"}, `^\{"version":1,"outcome":"uncertain"\}\n$`,
			`^` + failureLine("status") + `pr-guard: uncertain\n$`},
		// Only doctor copies the program's stderr. The line starts on its own.
		{[]string{"doctor", "--backend", path}, `"outcome":"uncertain"`,
			`^synthetic-marker\n` + failureLine("lanes") + `pr-guard: uncertain\n$`},
	} {
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), tc.args, strings.NewReader(`{"repository":"synthetic-marker","pull_request":1}`), &out, &diag, adapter.Example)
		if code != 4 || !regexp.MustCompile(tc.out).MatchString(out.String()) || !regexp.MustCompile(tc.diag).MatchString(diag.String()) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", tc.args[0], code, out.String(), diag.String())
		}
	}
}

// With mcp, stdout has only the protocol. Each failed request, also the release
// at the end, has its line on stderr.
func TestBackendFailureLineMCP(t *testing.T) {
	path, _ := script(t, `echo synthetic-marker >&2; echo synthetic-marker; exit 3`)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "mcp", "--backend", path)
	var diag bytes.Buffer
	cmd.Stderr = &diag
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
	io.WriteString(in, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"example","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"status","arguments":{"pull_request":1}}}
`)
	answered := false
	for lines := bufio.NewScanner(out); lines.Scan(); {
		var message struct {
			JSONRPC string
			ID      int
		}
		if err := json.Unmarshal(lines.Bytes(), &message); err != nil || message.JSONRPC != "2.0" {
			t.Errorf("stdout has %q", lines.Text())
		}
		if message.ID == 2 {
			answered = true
			in.Close()
		}
	}
	if err := cmd.Wait(); err != nil || !answered {
		t.Fatalf("answered %t: %v, stderr %q", answered, err, diag.String())
	}
	if want := `^` + failureLine("status") + failureLine("release") + `$`; !regexp.MustCompile(want).MatchString(diag.String()) {
		t.Errorf("stderr %q", diag.String())
	}
}
