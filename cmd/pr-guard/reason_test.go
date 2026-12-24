package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/mikomiel/pr-guard/internal/adapter"
)

func TestCLIReasons(t *testing.T) {
	const usage, version = `{"outcome":"invalid_request"}`, `{"outcome":"invalid_request","reason":"unsupported_version"}`
	for _, tc := range []struct{ command, input, want string }{
		{"read --version 2 status", `{"pull_request":1}`, `{"version":2,"outcome":"invalid_request","reason":"unsupported_version"}`},
		{"read --version 2 status", `{}`, `{"version":2,"outcome":"invalid_request","reason":"unsupported_version"}`},
		{"read --version 01 status", `{}`, version},
		{"read --version synthetic-marker status", `{}`, version},
		{"read --version  status", `{}`, version}, // An empty value.
		{"read --version 99999999999999999999 status", `{}`, version},
		{"read --version 1", `{}`, usage},
		{"read status extra", `{}`, usage},
		{"read synthetic-marker", `{}`, `{"version":1,"outcome":"invalid_request","reason":"unknown_operation"}`},
		{"read --version 2 synthetic-marker", `{}`, `{"version":2,"outcome":"invalid_request","reason":"unsupported_version"}`},
		{"read lanes", `{}` + strings.Repeat(" ", maxInput), `{"version":1,"outcome":"invalid_request","reason":"arguments_too_large"}`},
		{"read lanes", ``, `{"version":1,"outcome":"invalid_request","reason":"malformed_arguments"}`},
		{"read status", `{"pull_request":"synthetic-marker"}`, `{"version":1,"outcome":"invalid_request","reason":"invalid_value","field":"pull_request"}`},
		{"read status", `{"pull_request":2}`, `{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}`},
		{"read wait_event", `{"pull_request":1,"after":2,"timeout_ms":1}`, `{"version":1,"outcome":"refused","reason":"unknown_cursor","field":"after"}`},
		{"read wait_event", `{"pull_request":1,"after":0,"timeout_ms":1,"until":"settled"}`, `{"version":1,"outcome":"ok","data":{"synthetic":true,"repository":"example","pull_request":1,"head":"` + head + `","cursor":0,"event":"timeout"}}`},
	} {
		var out, diag bytes.Buffer
		runCLI(t.Context(), strings.Split(tc.command, " "), strings.NewReader(tc.input), &out, &diag, adapter.Example)
		if out.String() != tc.want+"\n" || strings.Contains(diag.String(), "synthetic-marker") {
			t.Errorf("%.60q: stdout %q, stderr %q", tc.command, out.String(), diag.String())
		}
	}
}

func TestDoctorReason(t *testing.T) {
	var out bytes.Buffer
	code := runCLI(t.Context(), []string{"doctor"}, nil, &out, io.Discard, nil)
	if want := `{"version":1,"outcome":"refused","reason":"backend_unavailable",`; code != 3 || !strings.HasPrefix(out.String(), want) {
		t.Errorf("exit %d, stdout %s", code, out.String())
	}
}

// Only a rejected or refused read has a reason.
func TestInterruptedInputHasNoReason(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	open, w := io.Pipe()
	defer w.Close()
	for _, tc := range []struct {
		ctx  context.Context
		in   io.Reader
		want string
	}{
		{canceled, open, `{"version":1,"outcome":"canceled"}`},
		{t.Context(), iotest.ErrReader(errors.New("synthetic-marker")), `{"version":1,"outcome":"uncertain"}`},
	} {
		var out bytes.Buffer
		runCLI(tc.ctx, []string{"read", "status"}, tc.in, &out, io.Discard, adapter.Example)
		if out.String() != tc.want+"\n" {
			t.Errorf("stdout %q, want %q", out.String(), tc.want)
		}
	}
}

// The protocol makes arguments optional. The Go client always sends them.
func TestAbsentArguments(t *testing.T) {
	p := startPeer(t, "mcp", false)
	for i, tc := range []struct {
		params map[string]any
		want   string
	}{
		{map[string]any{"name": "lanes"}, `"pr-guard-outcome":"ok"`},
		{map[string]any{"name": "status"}, `"text":"invalid_request: missing_field (pull_request)"`},
		{map[string]any{"name": "lanes", "arguments": nil}, `"text":"invalid_request: malformed_arguments"`},
		{map[string]any{"name": "status", "arguments": nil}, `"text":"invalid_request: malformed_arguments"`},
	} {
		p.send(10+i, "tools/call", tc.params)
		p.read(10+i, "")
		if got := strings.ReplaceAll(p.out.Text(), "io.github.mikomiel/", ""); !strings.Contains(got, tc.want) {
			t.Errorf("%v: got %s", tc.params, got)
		}
	}
}
