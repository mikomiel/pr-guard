package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/adapter"
)

func TestCLIReasons(t *testing.T) {
	for _, tc := range []struct{ command, input, want string }{
		{"read --version 2 status", `{"pull_request":1}`, `{"version":2,"outcome":"invalid_request","reason":"unsupported_version"}`},
		{"read lanes", `{}` + strings.Repeat(" ", maxInput), `{"version":1,"outcome":"invalid_request","reason":"malformed_arguments"}`},
		{"read status", `{"pull_request":"synthetic-marker"}`, `{"version":1,"outcome":"invalid_request","reason":"invalid_value","field":"pull_request"}`},
		{"read status", `{"pull_request":2}`, `{"version":1,"outcome":"refused","reason":"not_found"}`},
	} {
		var out, diag bytes.Buffer
		runCLI(t.Context(), strings.Fields(tc.command), strings.NewReader(tc.input), &out, &diag, adapter.Example)
		if out.String() != tc.want+"\n" || strings.Contains(diag.String(), "synthetic-marker") {
			t.Errorf("%q: stdout %q, stderr %q", tc.command, out.String(), diag.String())
		}
	}
}
