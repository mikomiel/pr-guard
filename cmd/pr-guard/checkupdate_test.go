package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
		{"prerelease_json", "1.2.3-rc.1", "update_available", true, false, ""},
		{"newer_prerelease_json", "1.3.0-rc.1", "up_to_date", false, false, ""},
		{"pseudo_version_json", "1.2.4-0.20261230132400-80b8fae6ab60", "up_to_date", false, false, ""},
		{"dirty_json", "1.2.3+dirty", "up_to_date", false, false, ""},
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
				Getenv: func(string) string { return "" }, ReadFile: func(string) ([]byte, error) { return nil, errors.New("absent") },
				GOOS: "linux", Stdout: &out, Stderr: &diag,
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

func TestCompareRelease(t *testing.T) {
	for _, tc := range []struct {
		release, current string
		want             int
		ok               bool
	}{
		{"0.13.9", "0.14.0", -1, true},
		{"0.14.0", "v0.14.0", 0, true},
		{"0.14.1", "0.14.0", 1, true},
		{"0.10.0", "0.9.0", 1, true},
		{"0.13.9", "0.14.0-rc.1", -1, true},
		{"0.14.0", "0.14.0-rc.1", 1, true},
		{"0.13.0", "0.13.1-0.20261230132400-80b8fae6ab60", -1, true},
		{"0.13.1", "0.13.1-0.20261230132400-80b8fae6ab60", 1, true},
		{"0.13.9", "0.14.0+dirty", -1, true},
		{"0.14.0", "0.14.0+dirty", 0, true},
		{"0.14.0", "0.14.0-rc.1+dirty", 1, true},
		// Not a version of SemVer 2.0.0.
		{"0.14.0", "dev", 0, false},
		{"0.14.0", "", 0, false},
		{"0.14.0", "0.14", 0, false},
		{"0.14.0", "0.014.0", 0, false},
		{"0.14.0", "0.14.0-", 0, false},
		{"0.14.0", "0.14.0-rc.01", 0, false},
		{"0.14.0", "0.14.0+", 0, false},
		{"0.14.0", "0.99999999999999999999.0", 0, false},
		{"0.14.0-rc.1", "0.13.0", 0, false},
	} {
		if got, ok := compareRelease(tc.release, tc.current); got != tc.want || ok != tc.ok {
			t.Errorf("compareRelease(%q, %q) = %d, %t, want %d, %t", tc.release, tc.current, got, ok, tc.want, tc.ok)
		}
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
	noFile := func(string) bool { return false }
	noEnv := func(string) string { return "" }
	noRead := func(string) ([]byte, error) { return nil, errors.New("unreadable") }
	for _, tc := range []struct {
		exe, want, wantCmd string
		env                installEnv
	}{
		{"/x/uv/tools/mm-pr-guard/bin/pr-guard", "uv_tool", "uv tool upgrade mm-pr-guard", installEnv{}},
		{"/x/pipx/venvs/mm-pr-guard/bin/pr-guard", "pipx", "pipx upgrade mm-pr-guard", installEnv{}},
		{"/x/.claude/plugins/cache/pr-guard", "claude_plugin", "", installEnv{}},
		{"/x/.cache/uv/archive-v0/abc/pr-guard", "uvx", "uvx --refresh mm-pr-guard version", installEnv{}},
		{"/x/Library/Caches/uv/archive-v0/abc/bin/pr-guard", "uvx", "uvx --refresh mm-pr-guard version", installEnv{}},
		{"/x/uv/cache/environments-v2/abc/bin/pr-guard", "uvx", "uvx --refresh mm-pr-guard version", installEnv{}},
		{"/x/uv-cache/environments-v2/abc/bin/pr-guard", "uvx", "uvx --refresh mm-pr-guard version", installEnv{}},
		{hb, "homebrew", "", installEnv{}},
		{"/nix/store/abc-pr-guard/bin/pr-guard", "nix", "", installEnv{}},
		{"/usr/local/bin/pr-guard", "container", "", installEnv{fileExists: func(p string) bool { return p == "/.dockerenv" }}},
		{"/usr/local/bin/pr-guard", "container", "", installEnv{fileExists: func(p string) bool { return p == "/run/.containerenv" }}},
		{"/usr/local/bin/pr-guard", "container", "", installEnv{getenv: func(k string) string {
			if k == "KUBERNETES_SERVICE_HOST" {
				return "k8s.example.invalid"
			}
			return ""
		}}},
		{"/usr/local/bin/pr-guard", "container", "", installEnv{getenv: func(k string) string {
			if k == "container" {
				return "podman"
			}
			return ""
		}}},
		{"/usr/local/bin/pr-guard", "standalone", "Run pr-guard update for a release archive on Linux or macOS, go install github.com/mikomiel/pr-guard/cmd/pr-guard@v1.2.3 for a Go build, or download from GitHub Releases", installEnv{goos: "linux", fileExists: noFile, getenv: func(string) string { return "   " }, readFile: noRead}},
		{"/usr/local/bin/pr-guard", "standalone", "", installEnv{goos: "darwin", fileExists: noFile, getenv: noEnv, readFile: func(string) ([]byte, error) { return []byte("0::/docker/abc\n"), nil }}},
		{"/usr/local/bin/pr-guard", "standalone", "", installEnv{goos: "linux", readFile: func(string) ([]byte, error) { return []byte("0::/\n"), nil }}},
		{"/usr/local/bin/pr-guard", "standalone", "", installEnv{goos: "linux", readFile: func(string) ([]byte, error) { return []byte("0::/user.slice/user-1000.slice/session-1.scope\n"), nil }}},
		{"/usr/local/bin/pr-guard", "standalone", "", installEnv{goos: "linux", readFile: func(string) ([]byte, error) { return []byte("0::/init.scope\n"), nil }}},
	} {
		got, cmd := detectInstallMethod(tc.exe, tc.env, "1.2.3")
		if got != tc.want || cmd == "" || (tc.wantCmd != "" && cmd != tc.wantCmd) {
			t.Errorf("%q: got %q (%q), want %q (%q)", tc.exe, got, cmd, tc.want, tc.wantCmd)
		}
	}
	for _, cg := range []string{
		"12:pids:/docker/abc", "0::/system.slice/docker-abc.scope", "0::/kubepods.slice/pod-1",
		"0::/containerd/abc", "0::/cri-containerd-abc.scope", "0::/crio-abc.scope",
		"0::/machine.slice/libpod-abc.scope", "0::/lxc/ct1", "0::/buildkit/abc",
	} {
		env := installEnv{goos: "linux", fileExists: noFile, getenv: noEnv, readFile: func(string) ([]byte, error) { return []byte(cg + "\n"), nil }}
		if got, cmd := detectInstallMethod("/usr/local/bin/pr-guard", env, "1.2.3"); got != "container" || !strings.Contains(cmd, "Pull the new container image digest") {
			t.Errorf("cgroup %q: got %q (%q), want container", cg, got, cmd)
		}
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"tag_name":"v1.2.3","html_url":"https://github.com/mikomiel/pr-guard/releases/tag/v1.2.3"}`)
	}))
	t.Cleanup(srv.Close)
	var out, diag bytes.Buffer
	code := runCheckUpdate(t.Context(), nil, checkUpdateOptions{
		CurrentVersion: "1.0.0", EndpointURL: srv.URL, HTTPClient: srv.Client(),
		ExecutablePath: "/usr/local/bin/pr-guard", FileExists: noFile, Getenv: noEnv,
		ReadFile: func(string) ([]byte, error) { return []byte("0::/kubepods.slice/pod-1\n"), nil },
		GOOS:     "linux", Stdout: &out, Stderr: &diag,
	})
	var got checkUpdateResult
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || code != 0 || got.InstallMethod != "container" || !strings.Contains(got.UpdateCommand, "Pull the new container image digest") {
		t.Fatalf("check-update container: code=%d out=%q diag=%q err=%v", code, out.String(), diag.String(), err)
	}
}
