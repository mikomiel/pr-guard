package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/contract"
)

func TestCLI(t *testing.T) {
	uncertain := func(_ context.Context, r contract.Request) contract.Response {
		return contract.Response{Version: r.Version, Outcome: contract.Uncertain}
	}
	const input = `{"pull_request":1}`
	for _, tc := range []struct {
		command, input string
		backend        contract.Backend
		version        string
		want           contract.Outcome
		code           int
	}{
		{"doctor", "", adapter.Example, "1", contract.OK, 0},
		{"doctor", "", nil, "1", contract.Refused, 3},
		{"read status", input, adapter.Example, "1", contract.OK, 0},
		{"read --version 1 lanes", `{}`, adapter.Example, "1", contract.OK, 0},
		{"read --version 0 status", input, adapter.Example, "0", contract.Invalid, 2},
		{"read --version 2 status", input, adapter.Example, "2", contract.Invalid, 2},
		{"read --version 01 status", input, adapter.Example, "", contract.Invalid, 2},
		{"read --version synthetic-marker status", input, adapter.Example, "", contract.Invalid, 2},
		{"read --version", input, adapter.Example, "", contract.Invalid, 2},
		{"read --version 1", input, adapter.Example, "", contract.Invalid, 2},
		{"read --version synthetic-marker", input, adapter.Example, "", contract.Invalid, 2},
		{"read --version=1 lanes", `{}`, adapter.Example, "", contract.Invalid, 2},
		{"read --version=synthetic-marker lanes", `{}`, adapter.Example, "", contract.Invalid, 2},
		{"read --version 1 lanes extra", `{}`, adapter.Example, "", contract.Invalid, 2},
		{"read", input, adapter.Example, "", contract.Invalid, 2},
		{"read status extra", input, adapter.Example, "", contract.Invalid, 2},
		{"read status", `{"credentials":"synthetic-marker"}`, adapter.Example, "1", contract.Invalid, 2},
		{"read status", input + `{}`, adapter.Example, "1", contract.Invalid, 2},
		{"read status", `{`, adapter.Example, "1", contract.Invalid, 2},
		{"read lanes", `{}` + strings.Repeat(" ", maxInput-2), adapter.Example, "1", contract.OK, 0},
		{"read lanes", `{}` + strings.Repeat(" ", maxInput-1), adapter.Example, "1", contract.Invalid, 2},
		{"read status", `{"pull_request":2}`, adapter.Example, "1", contract.Refused, 3},
		{"read status", input, uncertain, "1", contract.Uncertain, 4},
		{"read synthetic-marker", `{}`, nil, "1", contract.Invalid, 2},
		{"version extra", "", nil, "", contract.Invalid, 2},
		{"--version extra", "", nil, "", contract.Invalid, 2},
		{"--version=synthetic-marker", "", nil, "", contract.Invalid, 2},
		{"cleanup --config=synthetic-marker", "", nil, "", contract.Invalid, 2},
		{"cleanup --config", "", nil, "", contract.Invalid, 2},
		{"cleanup --config /abs/config.toml --unstarted-max-age-seconds=synthetic-marker", "", nil, "", contract.Invalid, 2},
		{"cleanup --config /abs/config.toml --unstarted-max-age-seconds", "", nil, "", contract.Invalid, 2},
		{"config check --config=synthetic-marker", "", nil, "", contract.Invalid, 2},
		{"config check --config", "", nil, "", contract.Invalid, 2},
		{"config check --config /abs/config.toml extra", "", nil, "", contract.Invalid, 2},
		{"", "", nil, "", contract.Invalid, 2},
	} {
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), strings.Fields(tc.command), strings.NewReader(tc.input), &out, &diag, tc.backend)
		var got struct {
			Version json.RawMessage  `json:"version"`
			Outcome contract.Outcome `json:"outcome"`
			Data    json.RawMessage  `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("%q: %v", tc.command, err)
		}
		wantDiag := ""
		if tc.code != 0 {
			wantDiag = "pr-guard: " + string(tc.want) + "\n"
			switch tc.command {
			case "":
				wantDiag = "pr-guard: missing command. Run \"pr-guard help\" for usage.\n"
			case "read":
				wantDiag = "pr-guard: missing operation. Run \"pr-guard help\" for usage.\n"
			case "read --version 1":
				wantDiag = "pr-guard: missing operation. Run \"pr-guard help\" for usage.\n"
			case "read --version", "read --version synthetic-marker":
				wantDiag = "pr-guard: --version needs a number. Run \"pr-guard help\" for usage.\n"
			case "read --version 01 status", "read --version synthetic-marker status":
				wantDiag = "pr-guard: --version must be an integer\n"
			case "read --version=1 lanes", "read --version=synthetic-marker lanes":
				wantDiag = "pr-guard: write --version and the version number as two arguments. Run \"pr-guard help\" for usage.\n"
			case "--version=synthetic-marker":
				wantDiag = "pr-guard: --version takes no value. Run \"pr-guard help\" for usage.\n"
			case "cleanup --config=synthetic-marker", "config check --config=synthetic-marker":
				wantDiag = "pr-guard: write --config and the path as two arguments. Run \"pr-guard help\" for usage.\n"
			case "cleanup --config", "config check --config":
				wantDiag = "pr-guard: --config needs a path. Run \"pr-guard help\" for usage.\n"
			case "cleanup --config /abs/config.toml --unstarted-max-age-seconds=synthetic-marker":
				wantDiag = "pr-guard: write --unstarted-max-age-seconds and the number as two arguments. Run \"pr-guard help\" for usage.\n"
			case "cleanup --config /abs/config.toml --unstarted-max-age-seconds":
				wantDiag = "pr-guard: --unstarted-max-age-seconds needs a number. Run \"pr-guard help\" for usage.\n"
			case "read synthetic-marker":
				wantDiag = "pr-guard: unknown operation. Run \"pr-guard help\" for usage.\n"
			case "read status extra", "read --version 1 lanes extra", "version extra", "--version extra", "config check --config /abs/config.toml extra":
				wantDiag = "pr-guard: unexpected argument. Run \"pr-guard help\" for usage.\n"
			}
		}
		if code != tc.code || string(got.Version) != tc.version || got.Outcome != tc.want ||
			(got.Data != nil) != (code == 0) || diag.String() != wantDiag || strings.Contains(out.String(), "synthetic-marker") || strings.Contains(diag.String(), "synthetic-marker") {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", tc.command, code, out.String(), diag.String())
		}
	}
}

func TestVersionAndIOFailure(t *testing.T) {
	var out, diag bytes.Buffer
	code := runCLI(t.Context(), []string{"version"}, nil, &out, &diag, nil)
	var v struct {
		Name     string `json:"name"`
		Version  string `json:"version"`
		Contract int    `json:"contract_version"`
	}
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || code != 0 || diag.Len() != 0 ||
		v.Name != "pr-guard" || v.Version != "dev" || v.Contract != contract.Version {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
	}
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	if code := runCLI(t.Context(), []string{"version"}, nil, w, &diag, nil); code != 4 || diag.String() != "pr-guard: output failed\n" {
		t.Fatalf("output failure: exit %d, stderr %q", code, diag.String())
	}
	if code := runCLI(t.Context(), []string{"read", "status"}, r, io.Discard, io.Discard, nil); code != 4 {
		t.Fatalf("input failure: exit %d", code)
	}
}

func TestCancelCLIInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r, w := io.Pipe()
		defer r.Close()
		defer w.Close()
		done := make(chan int, 1)
		go func() { done <- runCLI(ctx, []string{"read", "status"}, r, io.Discard, io.Discard, adapter.Example) }()
		synctest.Wait()
		cancel()
		if code := <-done; code != 130 {
			t.Fatalf("canceled input: exit %d", code)
		}
	})
}

func TestCancelCLIWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var out, diag bytes.Buffer
		done := make(chan int, 1)
		go func() {
			in := strings.NewReader(`{"pull_request":1,"after":1,"timeout_ms":30000}`)
			done <- runCLI(ctx, []string{"read", "wait_event"}, in, &out, &diag, adapter.Example)
		}()
		synctest.Wait()
		cancel()
		if code := <-done; code != 130 || out.String() != "{\"version\":1,\"outcome\":\"canceled\"}\n" || diag.String() != "pr-guard: canceled\n" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
		}
	})
}
