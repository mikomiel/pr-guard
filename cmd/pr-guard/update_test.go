//go:build unix

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeArchive(t *testing.T, entries []struct {
	name string
	kind byte
	body []byte
	mode int64
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: e.mode, Size: int64(len(e.body))}
		if e.kind == tar.TypeSymlink {
			hdr.Size, hdr.Linkname = 0, "target"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.kind == tar.TypeReg {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tw.Close(), gw.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUpdateGatesAndArgs(t *testing.T) {
	noEnv := func(string) string { return "" }
	noRead := func(string) ([]byte, error) { return nil, os.ErrNotExist }
	hb := strings.Join([]string{"", "opt", "homebrew", "bin", "pr-guard"}, "/")
	var httpCalls int
	noNetClient := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		httpCalls++
		return nil, fmt.Errorf("unexpected HTTP request: %s", r.URL.Path)
	})}
	for _, tc := range []struct {
		exe, method, wantCmd string
		container            bool
	}{
		{"/x/uv/tools/mm-pr-guard/bin/pr-guard", "uv_tool", "uv tool upgrade mm-pr-guard", false},
		{"/x/.cache/uv/archive-v0/abc/pr-guard", "uvx", "uvx --refresh mm-pr-guard version", false},
		{"/x/Library/Caches/uv/archive-v0/abc/bin/pr-guard", "uvx", "uvx --refresh mm-pr-guard version", false},
		{"/x/pipx/venvs/mm-pr-guard/bin/pr-guard", "pipx", "pipx upgrade mm-pr-guard", false},
		{"/x/.claude/plugins/cache/pr-guard", "claude_plugin", "", false},
		{hb, "homebrew", "", false},
		{"/nix/store/abc-pr-guard/bin/pr-guard", "nix", "", false},
		{"/usr/local/bin/pr-guard", "container", "", true},
	} {
		var out, diag bytes.Buffer
		code := runUpdate(t.Context(), []string{"--version", "1.2.3"}, updateOptions{
			CurrentVersion: "1.0.0", HTTPClient: noNetClient, ExecutablePath: tc.exe, FileExists: func(string) bool { return tc.container },
			Getenv: noEnv, ReadFile: noRead, GOOS: "linux", GOARCH: "amd64", Stdout: &out, Stderr: &diag,
		})
		var res updateResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil || code != 3 || res.Outcome != "refused" || res.InstallMethod != tc.method || res.UpdateCommand == "" || (tc.wantCmd != "" && res.UpdateCommand != tc.wantCmd) {
			t.Fatalf("%s: code=%d out=%q diag=%q err=%v", tc.method, code, out.String(), diag.String(), err)
		}
		if httpCalls != 0 {
			t.Fatalf("%s: unexpected HTTP calls: %d", tc.method, httpCalls)
		}
	}
	exe := filepath.Join(t.TempDir(), "pr-guard")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := updateOptions{CurrentVersion: "2.0.0", ExecutablePath: exe, FileExists: func(string) bool { return false }, Getenv: noEnv, ReadFile: noRead, GOOS: "linux", GOARCH: "amd64"}
	// Unsupported platform.
	var out, diag bytes.Buffer
	opts := base
	opts.GOOS, opts.Stdout, opts.Stderr = "windows", &out, &diag
	if code := runUpdate(t.Context(), []string{"--version", "2.1.0"}, opts); code != 3 || !strings.Contains(diag.String(), "unsupported platform") {
		t.Fatalf("windows: code=%d diag=%q", code, diag.String())
	}
	// Downgrade refused.
	out.Reset()
	diag.Reset()
	opts = base
	opts.Stdout, opts.Stderr = &out, &diag
	if code := runUpdate(t.Context(), []string{"--version", "1.9.9"}, opts); code != 3 || !strings.Contains(diag.String(), "downgrade") {
		t.Fatalf("downgrade: code=%d diag=%q", code, diag.String())
	}
	// Equal version succeeds without downloading.
	out.Reset()
	diag.Reset()
	opts = base
	opts.Stdout, opts.Stderr = &out, &diag
	if code := runUpdate(t.Context(), []string{"--version", "2.0.0"}, opts); code != 0 || !strings.Contains(out.String(), `"status":"up_to_date"`) {
		t.Fatalf("up_to_date: code=%d out=%q diag=%q", code, out.String(), diag.String())
	}
	// Dry-run --check.
	out.Reset()
	diag.Reset()
	opts = base
	opts.Stdout, opts.Stderr = &out, &diag
	if code := runUpdate(t.Context(), []string{"--check", "--version", "2.1.0"}, opts); code != 0 || !strings.Contains(out.String(), `"status":"would_update"`) {
		t.Fatalf("check: code=%d out=%q diag=%q", code, out.String(), diag.String())
	}
	// A prerelease, a pseudo-version and a changed build are versions too.
	for _, tc := range []struct {
		current, target, want string
		code                  int
	}{
		{"2.0.0-rc.1", "1.9.9", `{"outcome":"refused"}`, 3},
		{"2.0.0-rc.1", "2.0.0", `"status":"would_update"`, 0},
		{"2.0.1-0.20261230132400-80b8fae6ab60", "2.0.0", `{"outcome":"refused"}`, 3},
		{"2.0.0+dirty", "1.9.9", `{"outcome":"refused"}`, 3},
		{"2.0.0+dirty", "2.0.0", `"status":"up_to_date"`, 0},
		{"dev", "1.9.9", `"status":"would_update"`, 0},
	} {
		out.Reset()
		diag.Reset()
		opts = base
		opts.CurrentVersion, opts.Stdout, opts.Stderr = tc.current, &out, &diag
		if code := runUpdate(t.Context(), []string{"--check", "--version", tc.target}, opts); code != tc.code || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("%s to %s: code=%d out=%q diag=%q", tc.current, tc.target, code, out.String(), diag.String())
		}
	}
	// Invalid/joined/duplicate/extra args.
	for _, args := range [][]string{{"--check=true"}, {"--check", "--check"}, {"--version"}, {"--version=1.2.3"}, {"--version", "v1.2.3"}, {"--version", "1.0.0", "--version", "1.2.3"}, {"synthetic-marker"}} {
		out.Reset()
		diag.Reset()
		code := runCLI(t.Context(), append([]string{"update"}, args...), nil, &out, &diag, nil)
		if code != 2 || out.String() != "{\"outcome\":\"invalid_request\"}\n" || !strings.Contains(diag.String(), helpHint) || strings.Contains(diag.String(), "synthetic-marker") {
			t.Fatalf("%v: code=%d out=%q diag=%q", args, code, out.String(), diag.String())
		}
	}
}

func TestUpdateHappyPathRedirectsAndFailures(t *testing.T) {
	const name = "pr-guard_1.2.3_linux_amd64"
	const archiveName = name + ".tar.gz"
	script := []byte("#!/bin/sh\nprintf '{\"name\":\"pr-guard\",\"version\":\"1.2.3\"}\\n'\n")
	goodArchive := makeArchive(t, []struct {
		name string
		kind byte
		body []byte
		mode int64
	}{{name + "/pr-guard", tar.TypeReg, script, 0o755}})
	sum := sha256.Sum256(goodArchive)
	goodSums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)

	var serveSums, serveArchive = goodSums, goodArchive
	var redirectTo string
	assetSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.2.3/SHA256SUMS":
			io.WriteString(w, serveSums)
		case "/v1.2.3/" + archiveName:
			if redirectTo != "" {
				w.Header().Set("Location", redirectTo)
				w.WriteHeader(http.StatusFound)
				return
			}
			w.Write(serveArchive)
		case "/final":
			w.Write(serveArchive)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(assetSrv.Close)
	u, _ := url.Parse(assetSrv.URL)
	run := func(t *testing.T, opts updateOptions) (int, string, string, string) {
		t.Helper()
		dir := t.TempDir()
		exe := filepath.Join(dir, "pr-guard")
		if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		opts.CurrentVersion, opts.DownloadBaseURL, opts.HTTPClient = "1.0.0", assetSrv.URL, assetSrv.Client()
		opts.AllowedDownloadHosts = []string{u.Hostname()}
		opts.ExecutablePath, opts.FileExists = exe, func(string) bool { return false }
		opts.Getenv, opts.ReadFile = func(string) string { return "" }, func(string) ([]byte, error) { return nil, os.ErrNotExist }
		opts.GOOS, opts.GOARCH, opts.Stdout, opts.Stderr = "linux", "amd64", &out, &diag
		code := runUpdate(t.Context(), []string{"--version", "1.2.3"}, opts)
		return code, out.String(), diag.String(), exe
	}
	okAtt := func(context.Context, string, string) error { return nil }

	// Happy path with allowed HTTPS redirect + real-exec defaultVerifyBinary.
	redirectTo = assetSrv.URL + "/final"
	code, out, diag, exe := run(t, updateOptions{VerifyAttestation: okAtt})
	if code != 0 || !strings.Contains(out, `"status":"updated"`) || diag != "" {
		t.Fatalf("happy: code=%d out=%q diag=%q", code, out, diag)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".pr-guard-update-*.tmp")); len(left) != 0 {
		t.Fatalf("leftover temp files: %v", left)
	}
	// Disallowed redirect host refused.
	redirectTo = "https://evil.invalid/" + archiveName
	if code, _, diag, _ := run(t, updateOptions{VerifyAttestation: okAtt}); code != 3 || !strings.Contains(diag, "redirect") {
		t.Fatalf("bad redirect: code=%d diag=%q", code, diag)
	}
	redirectTo = ""
	// Bad checksum & missing checksum refused.
	serveSums = fmt.Sprintf("%s  %s\n", strings.Repeat("0", 64), archiveName)
	if code, _, diag, _ := run(t, updateOptions{VerifyAttestation: okAtt}); code != 3 || !strings.Contains(diag, "checksum") {
		t.Fatalf("bad sum: code=%d diag=%q", code, diag)
	}
	serveSums = fmt.Sprintf("%s  other.tar.gz\n", hex.EncodeToString(sum[:]))
	if code, _, diag, _ := run(t, updateOptions{VerifyAttestation: okAtt}); code != 3 || !strings.Contains(diag, "missing checksum") {
		t.Fatalf("missing sum: code=%d diag=%q", code, diag)
	}
	serveSums = goodSums
	// Attestation failure fail-closed.
	if code, _, diag, _ := run(t, updateOptions{VerifyAttestation: func(context.Context, string, string) error { return errors.New("boom") }}); code != 3 || !strings.Contains(diag, "attestation") {
		t.Fatalf("attest: code=%d diag=%q", code, diag)
	}
	// Malicious tar cases (symlink, wrong path, duplicate entry).
	for label, entries := range map[string][]struct {
		name string
		kind byte
		body []byte
		mode int64
	}{
		"symlink":   {{name + "/pr-guard", tar.TypeSymlink, nil, 0o777}},
		"wrongpath": {{"other/pr-guard", tar.TypeReg, script, 0o755}},
		"duplicate": {{name + "/pr-guard", tar.TypeReg, script, 0o755}, {name + "/pr-guard", tar.TypeReg, script, 0o755}},
	} {
		serveArchive = makeArchive(t, entries)
		s := sha256.Sum256(serveArchive)
		serveSums = fmt.Sprintf("%s  %s\n", hex.EncodeToString(s[:]), archiveName)
		if code, _, _, exe := run(t, updateOptions{VerifyAttestation: okAtt}); code != 3 {
			t.Fatalf("%s: expected 3, got %d", label, code)
		} else if got, _ := os.ReadFile(exe); string(got) != "old" {
			t.Fatalf("%s: modified executable", label)
		} else if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".pr-guard-update-*.tmp")); len(left) != 0 {
			t.Fatalf("%s: leaked tmp: %v", label, left)
		}
	}
	// Pre-swap version mismatch leaves original untouched and cleans .tmp.
	serveArchive = goodArchive
	serveSums = goodSums
	if code, _, diag, exe := run(t, updateOptions{VerifyAttestation: okAtt, VerifyBinary: func(context.Context, string, string) error { return errors.New("bad version") }}); code != 3 || !strings.Contains(diag, "bad version") {
		t.Fatalf("verify: code=%d diag=%q", code, diag)
	} else if got, _ := os.ReadFile(exe); string(got) != "old" {
		t.Fatalf("verify modified executable")
	} else if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".pr-guard-update-*.tmp")); len(left) != 0 {
		t.Fatalf("verify leaked tmp: %v", left)
	}
	// Canceled context exits 130 with canceled JSON.
	cctx, ccancel := context.WithCancel(t.Context())
	ccancel()
	dir := t.TempDir()
	cexe := filepath.Join(dir, "pr-guard")
	if err := os.WriteFile(cexe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	var cout, cdiag bytes.Buffer
	if code := runUpdate(cctx, []string{"--version", "1.2.3"}, updateOptions{
		CurrentVersion: "1.0.0", DownloadBaseURL: assetSrv.URL, HTTPClient: assetSrv.Client(),
		AllowedDownloadHosts: []string{u.Hostname()}, ExecutablePath: cexe, FileExists: func(string) bool { return false },
		Getenv: func(string) string { return "" }, ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		GOOS: "linux", GOARCH: "amd64", Stdout: &cout, Stderr: &cdiag,
	}); code != 130 || cout.String() != "{\"outcome\":\"canceled\"}\n" {
		t.Fatalf("update canceled: code=%d out=%q diag=%q", code, cout.String(), cdiag.String())
	}
}

type cancelBody struct{ cancel context.CancelFunc }

func (c cancelBody) Read([]byte) (int, error) { c.cancel(); return 0, io.ErrUnexpectedEOF }
func (c cancelBody) Close() error             { return nil }

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckUpdateBodyReadCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &http.Client{Transport: rtFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: cancelBody{cancel}}, nil
	})}
	var out, diag bytes.Buffer
	code := runCheckUpdate(ctx, nil, checkUpdateOptions{
		CurrentVersion: "1.0.0", EndpointURL: "https://example.invalid/latest", HTTPClient: client, Stdout: &out, Stderr: &diag,
	})
	if code != 130 || out.String() != "{\"outcome\":\"canceled\"}\n" {
		t.Fatalf("code=%d out=%q diag=%q", code, out.String(), diag.String())
	}
}

func TestStageBinaryCleansUpOnLateError(t *testing.T) {
	type entry = struct {
		name string
		kind byte
		body []byte
		mode int64
	}
	const member = "pkg/pr-guard"
	body := []byte("#!/bin/sh\necho ok\n")
	bin := entry{member, tar.TypeReg, body, 0o755}
	gzRaw := func(raw []byte) []byte {
		var out bytes.Buffer
		gw := gzip.NewWriter(&out)
		_, _ = gw.Write(raw)
		_ = gw.Close()
		return out.Bytes()
	}
	good := makeArchive(t, []entry{bin})
	var raw bytes.Buffer
	gr, _ := gzip.NewReader(bytes.NewReader(good))
	_, _ = io.Copy(&raw, gr)
	_ = gr.Close()
	tail := append(raw.Bytes()[:raw.Len()-1024], bytes.Repeat([]byte("x"), 512)...)
	var trunc bytes.Buffer
	tgw := gzip.NewWriter(&trunc)
	tw := tar.NewWriter(tgw)
	_ = tw.WriteHeader(&tar.Header{Name: member, Typeflag: tar.TypeReg, Mode: 0o755, Size: 64})
	_, _ = tw.Write([]byte("short"))
	_ = tgw.Close()
	for _, tc := range []struct {
		name    string
		archive []byte
		wantErr bool
	}{
		{"happy", good, false},
		{"unsafe_after_binary", makeArchive(t, []entry{bin, {"../escape", tar.TypeReg, []byte("x"), 0o644}}), true},
		{"duplicate_binary", makeArchive(t, []entry{bin, bin}), true},
		{"malformed_trailing_tar", gzRaw(tail), true},
		{"truncated_body", trunc.Bytes(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "a.tar.gz")
			if err := os.WriteFile(p, tc.archive, 0o600); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			tmp, err := stageBinary(p, member, root, 0o755)
			left, _ := filepath.Glob(filepath.Join(dir, ".pr-guard-update-*.tmp"))
			if tc.wantErr && (err == nil || len(left) != 0) {
				t.Fatalf("wantErr: tmp=%q err=%v left=%v", tmp, err, left)
			}
			if !tc.wantErr && (err != nil || tmp == "" || len(left) != 1) {
				t.Fatalf("happy: tmp=%q err=%v left=%v", tmp, err, left)
			}
		})
	}
}

func TestUpdateRefusesMarkerlessContainer(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected HTTP request: %s", r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	exe := filepath.Join(t.TempDir(), "pr-guard")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, envK, envV, cgroup string }{
		{"k8s", "KUBERNETES_SERVICE_HOST", "k8s.example.invalid", ""},
		{"container_env", "container", "podman", ""},
		{"cgroup_kubepods", "", "", "0::/kubepods.slice/pod-1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			code := runUpdate(t.Context(), []string{"--version", "1.2.3"}, updateOptions{
				CurrentVersion: "1.0.0", DownloadBaseURL: srv.URL, HTTPClient: srv.Client(),
				ExecutablePath: exe, FileExists: func(string) bool { return false },
				Getenv:   func(k string) string { return map[string]string{tc.envK: tc.envV}[k] },
				ReadFile: func(string) ([]byte, error) { return []byte(tc.cgroup), nil },
				GOOS:     "linux", GOARCH: "amd64", Stdout: &out, Stderr: &diag,
			})
			var res updateResult
			if err := json.Unmarshal(out.Bytes(), &res); err != nil || code != 3 ||
				res.Outcome != "refused" || res.InstallMethod != "container" ||
				!strings.Contains(res.UpdateCommand, "Pull the new container image digest") {
				t.Fatalf("code=%d out=%q diag=%q err=%v", code, out.String(), diag.String(), err)
			}
		})
	}
}
