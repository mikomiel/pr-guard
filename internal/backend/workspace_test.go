//go:build linux || darwin

package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

type fixture struct {
	t                *testing.T
	root, state, url string
	log              bytes.Buffer // What the operator is told. Not for parallel calls.
}

// newFixture serves a repository with one commit over HTTP.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{t: t, root: root, state: filepath.Join(root, "state")}
	f.git("init", "--quiet", "--initial-branch=main", "seed")
	f.git("-C", "seed", "commit", "--quiet", "--allow-empty", "-m", "base")
	f.git("clone", "--quiet", "--bare", "seed", "owner/name.git")
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(&cgi.Handler{Path: bin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}})
	t.Cleanup(server.Close)
	f.url = server.URL
	old := diagnostics
	diagnostics = &f.log
	t.Cleanup(func() { diagnostics = old })
	return f
}

func (f *fixture) git(args ...string) {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Example", "-c", "user.email=example@example.com"}, args...)...)
	cmd.Dir = f.root
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatal(err, string(out))
	}
}

// config is a new file of one principal. All of them share the state directory.
func (f *fixture) config(principal, extra string) *config.Config {
	f.t.Helper()
	cfg, _ := load(f.t, "version = 1\nstate_dir = \""+f.state+"\"\nworkspace_dir = \""+filepath.Join(f.root, "work")+
		"\"\nprincipal = \""+principal+"\"\n[forge]\nkind = \"forgejo\"\nurl = \""+f.url+"\"\ntoken = %TOKEN%\n"+
		"[[repositories]]\nalias = \"sample\"\nrepository = \"owner/name\"\n"+extra)
	return cfg
}

func call(t *testing.T, cfg *config.Config, session, operation, arguments string) string {
	t.Helper()
	var out bytes.Buffer
	request := `{"version":1,"session":"` + session + `","operation":"` + operation + `","arguments":` + arguments + `}`
	if err := Serve(cfg, strings.NewReader(request), &out, watch); err != nil {
		t.Error(operation, err)
	}
	if strings.Contains(out.String(), marker) || strings.Contains(out.String(), "127.0.0.1") {
		t.Error("the reply shows too much:", out.String())
	}
	return strings.TrimSuffix(out.String(), "\n")
}

func want(t *testing.T, got string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(got, part) {
			t.Errorf("%s: no %s", got, part)
		}
	}
}

func (f *fixture) prepare(cfg *config.Config, session string) (handle string) {
	f.t.Helper()
	got := call(f.t, cfg, session, "prepare", `{"repository":"sample"}`)
	handle = regexp.MustCompile(`work-[a-z0-9]+`).FindString(got)
	want(f.t, got, `"outcome":"ok"`, `"path":"`+filepath.Join(f.root, "work", handle)+`"`)
	return handle
}

// A stop of the process ends a fetch that hangs.
func TestPrepareStopped(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	f.url = server.URL
	cfg := f.config("agent", "")
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- Serve(cfg, strings.NewReader(`{"version":1,"session":"one","operation":"prepare","arguments":{"repository":"sample"}}`),
			&out, func() (context.Context, context.CancelFunc) { return ctx, cancel })
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("not stopped")
	}
	want(t, out.String(), `"backend_unavailable"`)
	work, _ := filepath.Glob(f.root + "/work/*")
	records, _ := filepath.Glob(f.state + "/workspaces/*.json")
	if work != nil || records != nil {
		t.Error("left", work, records)
	}
}

func TestAnswer(t *testing.T) {
	f := newFixture(t)
	for err, outcome := range map[error]string{
		workspace.ErrUnresolved: "uncertain",
		// A wait for a lock that ran out of time.
		fmt.Errorf("%w: %w", workspace.ErrUnavailable, store.ErrBusy): "refused backend_unavailable",
	} {
		res := answer(nil, err)
		if got := strings.TrimSpace(string(res.Outcome) + " " + string(res.Reason)); got != outcome {
			t.Error(err, got)
		}
	}
	want(t, f.log.String(), "pr-guard: backend: ")
}

// manual returns the sh blocks of a part of docs/cli.md, with the paths of f.
func (f *fixture) manual(heading, handle string) (blocks []string) {
	f.t.Helper()
	doc, err := os.ReadFile("../../docs/cli.md")
	if err != nil {
		f.t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n"+heading+"\n")
	section, _, _ = strings.Cut(section, "\n##")
	paths := strings.NewReplacer("/var/lib/pr-guard-work", filepath.Join(f.root, "work"), "/var/lib/pr-guard", f.state,
		"work-example", handle)
	for _, block := range regexp.MustCompile("(?s)```sh\n(.*?)```").FindAllStringSubmatch(section, -1) {
		blocks = append(blocks, paths.Replace(block[1]))
	}
	if blocks == nil {
		f.t.Fatal("no commands in docs/cli.md below ", heading)
	}
	return blocks
}

func (f *fixture) sh(script string) string {
	f.t.Helper()
	out, err := exec.Command("sh", "-ec", script).CombinedOutput()
	if err != nil {
		f.t.Fatal(err, string(out))
	}
	return string(out)
}

// The request of the manual makes a workspace.
func TestRequestByHand(t *testing.T) {
	f := newFixture(t)
	found := regexp.MustCompile(`'(\{.*\})'`).FindStringSubmatch(f.manual("### Workspaces", "")[0])
	if found == nil {
		t.Fatal("no request in docs/cli.md")
	}
	var out bytes.Buffer
	if err := Serve(f.config("agent", ""), strings.NewReader(found[1]), &out, watch); err != nil {
		t.Fatal(err)
	}
	want(t, out.String(), `"outcome":"ok"`)
}

// A changed configuration stops prepare until the command of the manual.
func TestRepairByHand(t *testing.T) {
	f := newFixture(t)
	cfg := f.config("agent", "")
	f.git("-C", filepath.Join("work", f.prepare(cfg, "one")), "config", "user.name", "Example")
	want(t, call(t, cfg, "one", "prepare", `{"repository":"sample"}`), `"backend_unavailable"`)
	f.sh(f.manual("#### Keep the Git configuration", "")[0])
	f.prepare(cfg, "one")
}

// The commands of the manual remove a workspace and free its place. They run
// nothing that the agent can set.
func TestRemoveByHand(t *testing.T) {
	f := newFixture(t)
	cfg := f.config("agent", "max_workspaces = 1\n")
	ran, program := filepath.Join(f.root, "ran"), filepath.Join(f.root, "program")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, killed := range []bool{false, true} {
		handle := f.prepare(cfg, "one")
		dir := filepath.Join(f.root, "work", handle)
		admin := filepath.Join(f.state, "clones", "sample.git", "worktrees", handle)
		record := filepath.Join(f.state, "workspaces", handle+".json")
		if killed { // The record is there before the directory.
			if err := errors.Join(os.RemoveAll(dir), os.RemoveAll(admin)); err != nil {
				t.Fatal(err)
			}
		} else {
			f.git("-C", dir, "config", "core.fsmonitor", program)
		}
		blocks := f.manual("#### Remove a workspace by hand", handle)
		want(t, f.sh(blocks[0]), record)
		for _, block := range blocks[1:] {
			f.sh(block)
		}
		for _, path := range []string{dir, admin, record, filepath.Join(f.state, "workspaces", handle+".lock")} {
			if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Error("left", path, err)
			}
		}
		if _, err := os.Lstat(ran); err == nil {
			t.Error("a program of the workspace ran")
		}
		if !killed {
			f.git("config", "--file", filepath.Join(f.state, "clones", "sample.git", "config"), "--unset", "core.fsmonitor")
		}
	}
	f.prepare(cfg, "one")
}

func TestPrepareRefused(t *testing.T) {
	f := newFixture(t)
	cfg := f.config("agent", "max_workspaces = 1\n")
	for arguments, reply := range map[string]string{
		`{"repository":"other"}`: `"reason":"not_found","field":"repository"`,
		`{}`:                     `"reason":"missing_field","field":"repository"`,
		`{"repository":"sample","base":"` + head + `"}`: `"reason":"stale_revision","field":"base"`,
	} {
		want(t, call(t, cfg, "one", "prepare", arguments), reply)
	}
	for name, unset := range map[string]func(*config.Config){
		"state_dir":     func(c *config.Config) { c.StateDir = "" },
		"workspace_dir": func(c *config.Config) { c.WorkspaceDir = "" },
		"principal":     func(c *config.Config) { c.Principal = "" },
		"forge":         func(c *config.Config) { c.Forge = nil },
		"token":         func(c *config.Config) { c.Forge.Token.File = filepath.Join(f.root, "none") },
		"label":         func(*config.Config) {},
	} {
		broken := f.config("agent", "")
		unset(broken)
		session := "one"
		if name == "label" {
			session = ""
		}
		f.log.Reset()
		if got := call(t, broken, session, "prepare", `{"repository":"sample"}`); got != refused {
			t.Error(name, got)
		}
		switch name {
		case "token":
			want(t, f.log.String(), "pr-guard: backend: cannot read the token\n")
		case "label": // The adapter always sends one.
		default:
			want(t, f.log.String(), "pr-guard: backend: prepare needs [forge], state_dir, workspace_dir and principal\n")
		}
	}
	if found, _ := filepath.Glob(f.root + "/work/*"); found != nil {
		t.Error("made", found)
	}
	// Without a label, nothing is said about a repository.
	if got := call(t, cfg, "", "prepare", `{"repository":"other"}`); got != refused {
		t.Error(got)
	}
	f.prepare(cfg, "one")
	want(t, call(t, cfg, "one", "prepare", `{"repository":"sample"}`), `"requirements_not_met"`, `"field":"repository"`)
	f.git("-C", "seed", "commit", "--quiet", "--amend", "--allow-empty", "-m", "other")
	f.git("-C", "seed", "push", "--quiet", "--force", "../owner/name.git", "main")
	want(t, call(t, f.config("agent", ""), "one", "prepare", `{"repository":"sample"}`), `"requirements_not_met"`, "rewritten")
}
