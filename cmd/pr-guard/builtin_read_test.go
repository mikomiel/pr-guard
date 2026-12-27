//go:build unix

package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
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
			const refused = `{"version":1,"outcome":"refused","reason":"backend_unavailable"}` + "\n"
			if !cmd.ProcessState.Success() || out.String() != refused {
				t.Errorf("backend: %v, stdout %q", cmd.ProcessState, out.String())
			}
			if pid > 0 && syscall.Kill(pid, 0) != syscall.ESRCH {
				t.Errorf("the token command %d still runs", pid)
			}
		})
	}
}
