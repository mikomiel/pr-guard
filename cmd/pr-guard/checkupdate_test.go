package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckUpdateStatusesAndFormats(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("unexpected Accept: %q", r.Header.Get("Accept"))
		}
		io.WriteString(w, `{"tag_name":"v1.2.3","html_url":"https://github.com/mikomiel/pr-guard/releases/tag/v1.2.3"}`)
	}))
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		name, current, status string
		available             bool
		text                  bool
		wantText              string
	}{
		{"update_json", "1.0.0", "update_available", true, false, ""},
		{"up_to_date_json", "1.2.3", "up_to_date", false, false, ""},
		{"newer_json", "2.0.0", "up_to_date", false, false, ""},
		{"dev_json", "dev", "dev_build", false, false, ""},
		{"update_text", "1.0.0", "update_available", true, true, "update available: 1.0.0 -> 1.2.3"},
		{"up_to_date_text", "1.2.3", "up_to_date", false, true, "up to date: 1.2.3 (latest 1.2.3)"},
		{"dev_text", "dev", "dev_build", false, true, "dev build: dev (latest release 1.2.3)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			var args []string
			if tc.text {
				args = []string{"--text"}
			}
			code := runCheckUpdate(t.Context(), args, checkUpdateOptions{
				CurrentVersion: tc.current, EndpointURL: srv.URL, HTTPClient: srv.Client(),
				ExecutablePath: "/usr/local/bin/pr-guard", FileExists: func(string) bool { return false },
				Stdout: &out, Stderr: &diag,
			})
			if code != 0 || diag.Len() != 0 {
				t.Fatalf("code=%d out=%q diag=%q", code, out.String(), diag.String())
			}
			if tc.text {
				if !strings.Contains(out.String(), tc.wantText) {
					t.Fatalf("text=%q missing %q", out.String(), tc.wantText)
				}
				return
			}
			var got checkUpdateResult
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("invalid json %q: %v", out.String(), err)
			}
			if got.Outcome != "ok" || got.Status != tc.status || got.UpdateAvailable != tc.available ||
				got.LatestVersion != "1.2.3" || got.InstallMethod != "standalone" {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestCheckUpdateRefusalsAndInvalidArgs(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			w.Header().Set("Location", "https://example.invalid/")
			w.WriteHeader(http.StatusFound)
		case "/big":
			io.WriteString(w, strings.Repeat("a", maxCheckUpdateBytes+1))
		case "/bad-json":
			io.WriteString(w, "{")
		case "/bad-tag":
			io.WriteString(w, `{"tag_name":"1.2.3"}`)
		case "/bad-url":
			io.WriteString(w, `{"tag_name":"v1.2.3","html_url":"https://evil.invalid/mikomiel/pr-guard/releases/tag/v1.2.3"}`)
		case "/status":
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		name, endpoint, wantDiag string
	}{
		{"http_endpoint", "http://example.invalid/latest", "HTTPS"},
		{"query_endpoint", srv.URL + "/ok?a=1", "HTTPS"},
		{"redirect", srv.URL + "/redirect", "redirects"},
		{"oversize", srv.URL + "/big", "1 MiB"},
		{"bad_json", srv.URL + "/bad-json", "JSON"},
		{"bad_tag", srv.URL + "/bad-tag", "tag"},
		{"bad_url", srv.URL + "/bad-url", "release URL"},
		{"http_503", srv.URL + "/status", "503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			code := runCheckUpdate(t.Context(), nil, checkUpdateOptions{
				CurrentVersion: "1.0.0", EndpointURL: tc.endpoint, HTTPClient: srv.Client(),
				Stdout: &out, Stderr: &diag,
			})
			if code != 3 || out.String() != "{\"outcome\":\"refused\"}\n" || !strings.Contains(diag.String(), tc.wantDiag) {
				t.Fatalf("code=%d out=%q diag=%q", code, out.String(), diag.String())
			}
		})
	}
	for _, tc := range [][]string{{"--text=true"}, {"--text", "--text"}, {"synthetic-marker"}} {
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), append([]string{"check-update"}, tc...), nil, &out, &diag, nil)
		if code != 2 || out.String() != "{\"outcome\":\"invalid_request\"}\n" ||
			!strings.Contains(diag.String(), helpHint) || strings.Contains(diag.String(), "synthetic-marker") {
			t.Fatalf("%v: code=%d out=%q diag=%q", tc, code, out.String(), diag.String())
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out, diag bytes.Buffer
	if code := runCheckUpdate(ctx, nil, checkUpdateOptions{CurrentVersion: "1.0.0", EndpointURL: srv.URL + "/status", HTTPClient: srv.Client(), Stdout: &out, Stderr: &diag}); code != 130 || out.String() != "{\"outcome\":\"canceled\"}\n" {
		t.Fatalf("canceled: code=%d out=%q diag=%q", code, out.String(), diag.String())
	}
}

func TestDetectInstallMethod(t *testing.T) {
	hb := strings.Join([]string{"", "opt", "homebrew", "bin", "pr-guard"}, "/")
	for _, tc := range []struct {
		exe, want string
		container bool
	}{
		{"/x/uv/tools/pr-guard/bin/pr-guard", "uv_tool", false},
		{"/x/pipx/venvs/pr-guard/bin/pr-guard", "pipx", false},
		{"/x/.claude/plugins/cache/pr-guard", "claude_plugin", false},
		{"/x/.cache/uv/archive-v0/abc/pr-guard", "claude_plugin", false},
		{hb, "homebrew", false},
		{"/nix/store/abc-pr-guard/bin/pr-guard", "nix", false},
		{"/usr/local/bin/pr-guard", "container", true},
		{"/usr/local/bin/pr-guard", "standalone", false},
	} {
		got, cmd := detectInstallMethod(tc.exe, func(string) bool { return tc.container }, "1.2.3")
		if got != tc.want || cmd == "" {
			t.Errorf("%q container=%v: got %q (%q), want %q", tc.exe, tc.container, got, cmd, tc.want)
		}
	}
}
