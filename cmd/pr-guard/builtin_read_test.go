//go:build unix

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/contract"
)

const pullReply = `{"number":7,"state":"open","merged":false,"draft":false,"head":{"sha":"0123456789abcdef0123456789abcdef01234567"},"base":{"ref":"main"}}`

// forgeConfig writes a configuration for a fake forge. Without token, the token
// is in a file.
func forgeConfig(t *testing.T, token string, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	file, path := filepath.Join(dir, "token"), filepath.Join(dir, "config.toml")
	if token == "" {
		token = "{ file = \"" + file + "\" }"
	}
	content := "version = 1\n[forge]\nkind = \"forgejo\"\nurl = \"" + server.URL + "\"\ntoken = " + token + "\n" +
		"[[repositories]]\nalias = \"sample\"\nrepository = \"owner/name\"\n"
	for name, text := range map[string]string{file: "synthetic-token\n", path: content} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// fakeForgejo has pull request 7 of owner/name, without reviews, and the given
// commit statuses of its head. It answers only the reads with the token.
func fakeForgejo(token string, statuses ...string) http.HandlerFunc {
	const repository = "/api/v1/repos/owner/name/"
	return func(w http.ResponseWriter, r *http.Request) {
		list := func(rows []string) {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(rows)))
			io.WriteString(w, "["+strings.Join(rows, ",")+"]")
		}
		switch {
		case r.Method != http.MethodGet || r.Header.Get("Authorization") != "token "+token:
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == repository+"pulls/7":
			io.WriteString(w, pullReply)
		case r.URL.Path == repository+"pulls" && strings.HasPrefix(r.URL.Query().Get("head"), "work-"), // Workspaces have none.
			r.URL.Path == repository+"pulls/7/reviews":
			list(nil)
		case r.URL.Path == repository+"statuses/"+head:
			list(statuses)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// The adapter accepts the replies of the built-in backend.
func TestBuiltInReads(t *testing.T) {
	path := forgeConfig(t, "", fakeForgejo("synthetic-token"))
	for operation, want := range map[string]string{
		"workflow_status": `"state":"open"`, "publish_requirements": `"required_checks":[]`,
		"status": `"conclusion":"pending"`, "ci_status": `"checks":[]`,
	} {
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{"read", "--config", path, operation}, strings.NewReader(`{"pull_request":7}`), &out, &diag, adapter.Example)
		if code != 0 || !strings.Contains(out.String(), want) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", operation, code, out.String(), diag.String())
		}
	}
}

// A SIGTERM during a read cancels it, also in the token command and in the last
// request. The process ends with its own reply, after it has stopped what it
// started.
func TestBackendStopsRead(t *testing.T) {
	for _, slow := range []string{"token command", "statuses"} {
		t.Run(slow, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			token := ""
			if slow == "token command" {
				token = `{ command = ["/bin/sh", "-c", "echo $$ >` + pidFile + `.new; mv ` + pidFile + `.new ` + pidFile + `; exec sleep 60"], timeout_seconds = 30 }`
			}
			asked, release := make(chan struct{}, 1), make(chan struct{})
			path := forgeConfig(t, token, func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.URL.Path, "/statuses/") {
					io.WriteString(w, pullReply)
					return
				}
				asked <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			})
			t.Cleanup(func() { close(release) })
			cmd := exec.Command(os.Args[0], "backend", "--config", path)
			cmd.Stdin = strings.NewReader(`{"version":1,"operation":"status","arguments":{"pull_request":7}}`)
			var out bytes.Buffer
			cmd.Stdout = &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill() })
			var pid int
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if token == "" && len(asked) > 0 {
					break
				}
				if raw, err := os.ReadFile(pidFile); err == nil {
					if pid, err = strconv.Atoi(strings.TrimSpace(string(raw))); err != nil {
						t.Fatal(err)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("nothing runs")
				}
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			waitAdapter(t, cmd, func() {})
			if cmd.ProcessState.ExitCode() != 130 || out.Len() != 0 {
				t.Errorf("backend: %v, stdout %q", cmd.ProcessState, out.String())
			}
			if pid > 0 && syscall.Kill(pid, 0) != syscall.ESRCH {
				t.Errorf("the token command %d still runs", pid)
			}
		})
	}
}

// Canceling a built-in read or wait_event returns canceled (exit 130) instead
// of refused: backend_unavailable.
func TestBuiltInReadCanceled(t *testing.T) {
	const canceledOut = `{"version":1,"outcome":"canceled"}` + "\n"
	for _, tc := range []struct {
		name      string
		operation string
		args      string
		signal    os.Signal
	}{
		{"status SIGTERM", "status", `{"pull_request":7}`, syscall.SIGTERM},
		{"status SIGINT", "status", `{"pull_request":7}`, syscall.SIGINT},
		{"status SIGHUP", "status", `{"pull_request":7}`, syscall.SIGHUP},
		{"wait_event SIGTERM", "wait_event", `{"pull_request":7,"after":0,"timeout_ms":60000,"until":"settled"}`, syscall.SIGTERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.signal == syscall.SIGHUP && signal.Ignored(syscall.SIGHUP) {
				t.Skip("SIGHUP is ignored")
			}
			asked, release := make(chan struct{}, 4), make(chan struct{})
			path := forgeConfig(t, "", func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/pulls/7") && !strings.Contains(r.URL.Path, "/reviews") {
					io.WriteString(w, pullReply)
					return
				}
				asked <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			})
			t.Cleanup(func() { close(release) })
			cmd := exec.Command(os.Args[0], "read", "--config", path, tc.operation)
			cmd.Stdin = strings.NewReader(tc.args)
			var out, diag bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &diag
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill() })
			select {
			case <-asked:
			case <-time.After(10 * time.Second):
				t.Fatal("request did not reach forge")
			}
			if err := cmd.Process.Signal(tc.signal); err != nil {
				t.Fatal(err)
			}
			waitAdapter(t, cmd, func() {})
			if cmd.ProcessState.ExitCode() != 130 || out.String() != canceledOut || diag.String() != "pr-guard: canceled\n" {
				t.Errorf("exit %d, stdout %q, stderr %q", cmd.ProcessState.ExitCode(), out.String(), diag.String())
			}
		})
	}
	for _, op := range []contract.Operation{contract.Status, contract.WaitEvent} {
		t.Run("program "+string(op), func(t *testing.T) {
			asked, release := make(chan struct{}, 4), make(chan struct{})
			path := forgeConfig(t, "", func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/pulls/7") && !strings.Contains(r.URL.Path, "/reviews") {
					io.WriteString(w, pullReply)
					return
				}
				asked <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			})
			t.Cleanup(func() { close(release) })
			p, err := adapter.NewBuiltIn(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			var failures bytes.Buffer
			p.Failures = &failures
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := contract.Request{Version: 1, Operation: op, PullRequest: 7}
			if op == contract.WaitEvent {
				req.TimeoutMS, req.Until = 60000, contract.UntilSettled
			}
			done := make(chan contract.Response, 1)
			go func() { done <- p.Read(ctx, req) }()
			select {
			case <-asked:
			case <-time.After(10 * time.Second):
				t.Fatal("request did not reach forge")
			}
			cancel()
			if res := <-done; res.Outcome != contract.Canceled || failures.Len() != 0 {
				t.Errorf("got %+v, failures %q", res, failures.String())
			}
		})
	}
}
