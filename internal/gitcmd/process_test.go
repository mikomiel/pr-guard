//go:build unix

package gitcmd

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/sandbox"
)

// fixture is a private clone with one workspace. The marker file shows that the
// script ran.
type fixture struct {
	t                    *testing.T
	root, marker, script string // The script writes the marker, then copies its input.
	clone, work          Repo
	runner               *Runner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: root, runner: r}
	f.marker, f.script = f.path("marker"), f.path("run.sh")
	f.write(f.script, "#!/bin/sh\necho ran >>'"+f.marker+"'\ncat\n")
	seed, clone, work := f.path("seed"), f.path("clone.git"), f.path("work")
	f.git(root, "init", "--quiet", "--template=", "--initial-branch=main", seed)
	f.write(filepath.Join(seed, "note"), "one\n")
	f.git(seed, "add", ".")
	f.git(seed, "commit", "--quiet", "-m", "base")
	f.git(root, "clone", "--quiet", "--bare", "--template=", seed, clone)
	f.git(clone, "config", "--remove-section", "remote.origin")
	f.git(clone, "worktree", "add", "--quiet", "--detach", work)
	f.clone = Repo{Dir: clone}
	f.work = Repo{Dir: clone, GitDir: filepath.Join(clone, "worktrees", "work"), WorkTree: work}
	return f
}

func (f *fixture) path(name string) string { return filepath.Join(f.root, name) }

func (f *fixture) write(path, content string) {
	f.t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0700), os.WriteFile(path, []byte(content), 0700)); err != nil {
		f.t.Fatal(err)
	}
}

// plain runs Git without this package, to set up and to show that a vector works.
func (f *fixture) plain(dir string, args ...string) (string, error) {
	cmd := sandbox.Git(f.t.Context(), dir, args...)
	cmd.Env = append(cmd.Env, "HOME="+f.root, "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, identity...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

var identity = []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
	"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	out, err := f.plain(dir, args...)
	if err != nil {
		f.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return out
}

func (f *fixture) ran() bool { return exists(f.marker) }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// The tests of this file use exec, which checks nothing.
func TestInheritedSettingsHaveNoEffect(t *testing.T) {
	f := newFixture(t)
	f.write(f.path(".gitconfig"), "[alias]\nx = !"+f.script+"\n")
	t.Setenv("HOME", f.root)
	t.Setenv("GIT_DIR", f.path("seed/.git"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "alias.y")
	t.Setenv("GIT_CONFIG_VALUE_0", "!"+f.script)
	t.Setenv("GIT_CONFIG_PARAMETERS", "'alias.z'='!"+f.script+"'")
	t.Setenv("GIT_SSH_COMMAND", f.script+" </dev/null;false")
	// The variable would win over this setting, which keeps ssh off the network.
	_, err := f.runner.exec(t.Context(), Command{Repo: f.clone, Args: []string{"ls-remote", "ssh://127.0.0.1/repo.git"},
		Env: []string{"GIT_ALLOW_PROTOCOL=ssh"}, Config: []string{"core.sshCommand=false"}})
	if err == nil || f.ran() {
		t.Errorf("SSH command: %v, ran = %v", err, f.ran())
	}
	// The last one is a system file, which Git reads unless it reads none.
	for _, c := range []Command{{Args: []string{"x"}}, {Args: []string{"y"}}, {Args: []string{"z"}},
		{Args: []string{"x"}, Env: []string{"GIT_CONFIG_SYSTEM=" + f.path(".gitconfig")}}} {
		c.Repo = f.work
		var exit *ExitError
		if _, err := f.runner.exec(t.Context(), c); !errors.As(err, &exit) || f.ran() {
			t.Errorf("alias %s %v: %v, ran = %v", c.Args[0], c.Env, err, f.ran())
		}
	}
	out, err := f.runner.exec(t.Context(), Command{Repo: f.work, Args: []string{"rev-parse", "--absolute-git-dir"}})
	if err != nil || string(out) != f.work.GitDir+"\n" {
		t.Errorf("out = %q, %v", out, err)
	}
}

func TestErrorsHaveNoSecretsAndNoCutOutput(t *testing.T) {
	f := newFixture(t)
	const secret = "synthetic-secret"
	_, err := f.runner.exec(t.Context(), Command{Repo: f.clone, Args: []string{"rev-parse", "--verify", secret},
		Config: []string{"x.y=" + secret}, Env: []string{"TOKEN=" + secret}})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("err = %v", err)
	}
	out, err := f.runner.exec(t.Context(), Command{Repo: f.clone, Args: []string{"cat-file", "commit", "main"}, MaxOutput: 8})
	if !errors.Is(err, ErrOutputTooLarge) || out != nil {
		t.Errorf("out = %q, %v", out, err)
	}
}

func TestNoMaintenance(t *testing.T) {
	f := newFixture(t)
	trace := f.path("trace")
	_, err := f.runner.exec(t.Context(), Command{Repo: f.clone, Args: []string{"fetch", "--quiet", f.path("seed"), "main"},
		Env: []string{"GIT_TRACE2_EVENT=" + trace}})
	if err != nil {
		t.Fatal(err)
	}
	events, err := os.ReadFile(trace)
	if err != nil || strings.Contains(string(events), `"maintenance"`) || strings.Contains(string(events), `"gc"`) {
		t.Errorf("maintenance ran: %v", err)
	}
}

// blocked returns a commit that holds index.lock while its hook waits.
func blocked(repo Repo, hooks string) Command {
	return Command{Repo: repo, Args: []string{"commit", "--quiet", "--all", "--allow-empty", "-m", "x"},
		Config: []string{"core.hooksPath=" + hooks}, Env: identity}
}

// hook writes a hook that ignores SIGTERM, as its child does, and writes both
// process IDs to pids.
func (f *fixture) hook() (hooks, pids string) {
	hooks, pids = f.path("hooks"), f.path("pids")
	f.write(filepath.Join(hooks, "pre-commit"),
		"#!/bin/sh\ntrap '' TERM\nsleep 60 &\necho $$ $! >'"+pids+".new'\nmv '"+pids+".new' '"+pids+"'\nwait\n")
	return hooks, pids
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timeout: " + what)
		}
	}
}

// gone waits until the processes of the hook have ended. Their sleep is longer
// than that wait.
func (f *fixture) gone(pids string) {
	f.t.Helper()
	text, err := os.ReadFile(pids)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, field := range strings.Fields(string(text)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			f.t.Fatal(err)
		}
		waitFor(f.t, "a process stayed", func() bool { return syscall.Kill(pid, 0) != nil })
	}
	if exists(filepath.Join(f.work.GitDir, "index.lock")) {
		f.t.Error("Git could not remove its index.lock")
	}
}

// A stop or the time limit of a Runner also ends a command that keeps the output
// of Git open: Git waits for an alias.
func TestStopEndsTheGroup(t *testing.T) {
	for _, name := range []string{"hook", "alias", "time limit"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			hooks, pids := f.hook()
			c := blocked(f.work, hooks)
			if name == "alias" {
				c = Command{Repo: f.work, Args: []string{"x"}, Config: []string{"alias.x=!'" + hooks + "/pre-commit'"}}
			}
			want := context.Canceled
			ctx, cancel := context.WithCancel(t.Context())
			if name == "time limit" {
				f.runner.limit, want = 3*time.Second, context.DeadlineExceeded
				ctx, cancel = f.runner.bounded(t.Context(), 0)
			}
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := f.runner.exec(ctx, c)
				done <- err
			}()
			waitFor(t, name, func() bool { return exists(pids) })
			if name != "alias" && !exists(filepath.Join(f.work.GitDir, "index.lock")) {
				t.Fatal("Git holds no lock")
			}
			if name != "time limit" {
				cancel()
			}
			start := time.Now()
			// The script sleeps 60 seconds.
			if err := <-done; !errors.Is(err, want) || time.Since(start) > 30*time.Second {
				t.Errorf("err = %v after %v", err, time.Since(start))
			}
			f.gone(pids)
		})
	}
}

// The test binary is the backend here. It cancels its context on SIGTERM.
func TestBackendSIGTERM(t *testing.T) {
	if root := os.Getenv("GITCMD_TEST_BACKEND"); root != "" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		r, err := New(os.Getenv("GITCMD_TEST_GIT"))
		if err != nil {
			t.Fatal(err)
		}
		clone := filepath.Join(root, "clone.git")
		repo := Repo{Dir: clone, GitDir: filepath.Join(clone, "worktrees/work"), WorkTree: filepath.Join(root, "work")}
		if _, err := r.exec(ctx, blocked(repo, filepath.Join(root, "hooks"))); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		return
	}
	f := newFixture(t)
	_, pids := f.hook()
	backend := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBackendSIGTERM$")
	backend.Env = append(os.Environ(), "GITCMD_TEST_BACKEND="+f.root, "GITCMD_TEST_GIT="+f.runner.path)
	if err := backend.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hook", func() bool { return exists(pids) })
	if err := backend.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := backend.Wait(); err != nil {
		t.Fatal(err)
	}
	f.gone(pids)
}

func envMap(env []string) map[string][]string {
	out := make(map[string][]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = append(out[k], v)
		}
	}
	return out
}

func TestEnvironmentWithTLSAndProxies(t *testing.T) {
	validVars := map[string]string{
		"SSL_CERT_FILE":  "/etc/ssl/cert.pem",
		"SSL_CERT_DIR":   "/etc/ssl/certs:/usr/local/share/ca-certificates",
		"GIT_SSL_CAINFO": "/etc/ssl/git.pem",
		"GIT_SSL_CAPATH": "/etc/ssl/git-certs",
		"HTTP_PROXY":     "http://127.0.0.1:8080",
		"HTTPS_PROXY":    "http://127.0.0.1:8080",
		"ALL_PROXY":      "socks5://127.0.0.1:1080",
		"http_proxy":     "http://127.0.0.1:8080",
		"https_proxy":    "http://127.0.0.1:8080",
		"all_proxy":      "socks5://127.0.0.1:1080",
	}
	lookup := func(vars map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
	}
	tlsKeys := []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH"}
	proxyKeys := []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"}

	for _, sub := range []string{"fetch", "ls-remote", "push"} {
		t.Run("transport/"+sub, func(t *testing.T) {
			env := envMap(environmentWith(Command{Args: []string{sub}}, lookup(validVars)))
			if _, ok := env["GIT_ALLOW_PROTOCOL"]; ok {
				t.Errorf("%s unexpectedly set GIT_ALLOW_PROTOCOL", sub)
			}
			for _, k := range tlsKeys {
				if got := env[k]; !slices.Equal(got, []string{validVars[k]}) {
					t.Errorf("%s: %s=%v, want [%q]", sub, k, got, validVars[k])
				}
			}
			for _, k := range proxyKeys {
				if got, ok := env[k]; ok {
					t.Errorf("%s leaked proxy %s=%v", sub, k, got)
				}
			}
		})
	}

	for _, sub := range []string{"status", "rev-parse"} {
		t.Run("non-transport/"+sub, func(t *testing.T) {
			env := envMap(environmentWith(Command{Args: []string{sub}}, lookup(validVars)))
			if got := env["GIT_ALLOW_PROTOCOL"]; !slices.Equal(got, []string{""}) {
				t.Errorf("%s: GIT_ALLOW_PROTOCOL=%v, want [\"\"]", sub, got)
			}
			for _, k := range append(slices.Clone(tlsKeys), proxyKeys...) {
				if got, ok := env[k]; ok {
					t.Errorf("%s leaked %s=%v", sub, k, got)
				}
			}
		})
	}

	t.Run("drops invalid tls values", func(t *testing.T) {
		invalid := map[string]string{
			"SSL_CERT_FILE":  "relative/cert.pem",
			"SSL_CERT_DIR":   "/etc/ssl/certs:",
			"GIT_SSL_CAINFO": "",
			"GIT_SSL_CAPATH": "/etc/ssl/git-certs\nFOO=1",
		}
		env := envMap(environmentWith(Command{Args: []string{"ls-remote"}}, lookup(invalid)))
		for _, k := range tlsKeys {
			if got, ok := env[k]; ok {
				t.Errorf("invalid %s was forwarded: %v", k, got)
			}
		}
		for _, badDir := range []string{":/etc/ssl/certs", "/etc/ssl/certs::/other", "/etc/ssl/certs:rel", "/etc/ssl/certs\x00", "/etc/ssl/certs\x7f"} {
			env := envMap(environmentWith(Command{Args: []string{"fetch"}}, lookup(map[string]string{"SSL_CERT_DIR": badDir})))
			if got, ok := env["SSL_CERT_DIR"]; ok {
				t.Errorf("invalid SSL_CERT_DIR=%q was forwarded: %v", badDir, got)
			}
		}
	})

	t.Run("c.Env override precedence", func(t *testing.T) {
		raw := environmentWith(Command{
			Args: []string{"fetch"},
			Env:  []string{"GIT_SSL_CAINFO=/override/ca.pem"},
		}, lookup(validVars))
		vals := envMap(raw)["GIT_SSL_CAINFO"]
		if len(vals) != 2 || vals[0] != "/etc/ssl/git.pem" || vals[1] != "/override/ca.pem" {
			t.Fatalf("GIT_SSL_CAINFO=%v, want forwarded then override", vals)
		}
	})
}

func TestLSRemoteTLSCAEnv(t *testing.T) {
	f := newFixture(t)
	mainSHA := f.git(f.clone.Dir, "rev-parse", "refs/heads/main")
	srv := httptest.NewTLSServer(&cgi.Handler{
		Path: f.runner.path,
		Args: []string{"http-backend"},
		Env: []string{
			"GIT_PROJECT_ROOT=" + f.root,
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_NOSYSTEM=1",
		},
	})
	t.Cleanup(srv.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_SSL_CAINFO", "")
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("SSL_CERT_DIR", "")
	t.Setenv("GIT_SSL_CAPATH", "")

	remoteURL := srv.URL + "/clone.git"
	if _, err := f.runner.exec(t.Context(), Command{Repo: f.clone, Args: []string{"ls-remote", remoteURL}}); err == nil {
		t.Fatalf("ls-remote succeeded without CA env vars")
	}

	t.Setenv("GIT_SSL_CAINFO", caFile)
	t.Setenv("SSL_CERT_FILE", caFile)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")

	out, err := f.runner.exec(t.Context(), Command{Repo: f.clone, Args: []string{"ls-remote", remoteURL}})
	if err != nil {
		t.Fatalf("ls-remote with CA env vars failed: %v", err)
	}
	if !strings.Contains(string(out), mainSHA+"\trefs/heads/main") {
		t.Fatalf("ls-remote output %q missing main SHA %s", out, mainSHA)
	}
}
