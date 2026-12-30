//go:build linux || darwin

package backend

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

type safeWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *safeWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type fixture struct {
	t                *testing.T
	root, state, url string
	log              bytes.Buffer // What the operator is told. Not for parallel calls.
	hooks            hooks        // Non-zero for parallel fixtures using context-scoped hooks.
}

// newFixture serves a repository with one commit over HTTP.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := initFixture(t)
	old := diagnostics
	diagnostics = &f.log
	t.Cleanup(func() { diagnostics = old })
	return f
}

// newParallelFixture is newFixture with diagnostics scoped to context hooks.
func newParallelFixture(t *testing.T) *fixture {
	t.Helper()
	f := initFixture(t)
	f.hooks = hooks{diagnostics: &safeWriter{w: &f.log}}
	return f
}

func initFixture(t *testing.T) *fixture {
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
	return f
}

// mustLock waits briefly for a record lock so a sibling test's fork cannot
// make test setup fail with a transient store.ErrBusy (see store.Lock.Close).
func mustLock(t *testing.T, dir *store.Dir, name string) *store.Lock {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		lock, err := dir.Lock(name)
		if !errors.Is(err, store.ErrBusy) {
			if err != nil {
				t.Fatal(err)
			}
			return lock
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (f *fixture) watch() (context.Context, context.CancelFunc) {
	if f.hooks.diagnostics == nil {
		return watch()
	}
	return context.WithCancel(withHooks(f.t.Context(), f.hooks))
}

func (f *fixture) call(cfg *config.Config, session, operation, arguments string) string {
	f.t.Helper()
	return callWith(f.t, f.watch, cfg, session, operation, arguments)
}

func withoutProxyEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			continue
		}
		out = append(out, entry)
	}
	return out
}

func (f *fixture) git(args ...string) {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Example", "-c", "user.email=example@example.com", "-c", "http.proxy="}, args...)...)
	cmd.Dir = f.root
	cmd.Env = withoutProxyEnv(os.Environ())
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
	return callWith(t, watch, cfg, session, operation, arguments)
}

func callWith(t *testing.T, watchFn func() (context.Context, context.CancelFunc), cfg *config.Config, session, operation, arguments string) string {
	t.Helper()
	var out bytes.Buffer
	request := `{"version":1,"session":"` + session + `","operation":"` + operation + `","arguments":` + arguments + `}`
	if err := Serve(cfg, strings.NewReader(request), &out, watchFn); err != nil {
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

func (f *fixture) prepare(cfg *config.Config, session string) (handle, argument string) {
	f.t.Helper()
	got := f.call(cfg, session, "prepare", `{"repository":"sample"}`)
	handle = regexp.MustCompile(`work-[a-z0-9]+`).FindString(got)
	want(f.t, got, `"outcome":"ok"`, `"path":"`+filepath.Join(f.root, "work", handle)+`"`)
	return handle, `{"handle":"` + handle + `"}`
}

// edit changes the record of a workspace on disk.
func (f *fixture) edit(handle string, change func(map[string]any)) {
	f.t.Helper()
	path := filepath.Join(f.state, "workspaces", handle+".json")
	var file struct {
		Version int            `json:"version"`
		Data    map[string]any `json:"data"`
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		err = jsonv2.Unmarshal(raw, &file)
	}
	if err == nil {
		change(file.Data)
		raw, err = jsonv2.Marshal(file)
	}
	if err == nil {
		err = os.WriteFile(path, raw, 0o600)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) leaseEnd(handle string) (end time.Time) {
	f.t.Helper()
	f.edit(handle, func(r map[string]any) { end, _ = time.Parse(time.RFC3339Nano, r["lease_end"].(string)) })
	return end
}

func (f *fixture) setLease(handle string, rest time.Duration) {
	f.t.Helper()
	f.edit(handle, func(r map[string]any) { r["lease_end"] = time.Now().Add(rest).UTC() })
}

const (
	busy    = `{"version":1,"outcome":"refused","reason":"busy"}`
	held    = `{"version":1,"outcome":"refused","reason":"held"}`
	unknown = `{"version":1,"outcome":"refused","reason":"unknown_workspace"}`
	done    = `{"version":1,"outcome":"ok"}`
)

func TestLease(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg, other := f.config("agent", ""), f.config("second", "")
	handle, arg := f.prepare(cfg, "one")
	want(t, f.call(cfg, "one", "lanes", `{}`), `"handle":"`+handle+`"`, `"holder":"self"`, `"unresolved":false`,
		`"path":"`+filepath.Join(f.root, "work", handle)+`"`, `"created_at":"`)
	want(t, f.call(cfg, "two", "lanes", `{"repository":"sample"}`), `"holder":"other"`)
	want(t, f.call(cfg, "", "lanes", `{}`), `"holder":"other"`)
	want(t, f.call(other, "one", "lanes", `{}`), `"lanes":[]`)
	for _, session := range []string{"one", "two"} {
		for _, arguments := range []string{arg, `{"handle":"work-none"}`} {
			if got := f.call(other, session, "claim", arguments); got != unknown {
				t.Error(got)
			}
		}
	}
	if found, _ := filepath.Glob(f.state + "/workspaces/work-none*"); found != nil {
		t.Error("made", found)
	}
	// A refused request and a listing do not renew the lease.
	f.setLease(handle, time.Minute)
	end := f.leaseEnd(handle)
	if got := f.call(cfg, "two", "claim", arg); got != held {
		t.Error(got)
	}
	want(t, f.call(cfg, "", "claim", arg), `"backend_unavailable"`)
	if got := f.call(other, "one", "claim", arg); got != unknown {
		t.Error(got)
	}
	f.call(cfg, "one", "lanes", `{}`)
	if !f.leaseEnd(handle).Equal(end) {
		t.Error("renewed")
	}
	want(t, f.call(cfg, "one", "claim", arg), `"lease_seconds":1800,"unresolved":false,"taken_over":false`)
	if f.leaseEnd(handle).Before(time.Now().Add(29 * time.Minute)) {
		t.Error("not renewed")
	}

	// The clock moved back. A refused claim and lanes cut the lease.
	for operation, arguments := range map[string]string{"claim": arg, "lanes": `{}`} {
		f.setLease(handle, 2*time.Hour)
		f.call(cfg, "two", operation, arguments)
		if f.leaseEnd(handle).After(time.Now().Add(30 * time.Minute)) {
			t.Error("not cut by", operation)
		}
	}

	// A running write: no claim, no release, and no unresolved report.
	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	f.edit(handle, func(r map[string]any) { r["unresolved"] = true })
	lock := mustLock(t, records, handle)
	end = f.leaseEnd(handle)
	if got := f.call(cfg, "one", "claim", arg); got != busy || !f.leaseEnd(handle).Equal(end) {
		t.Error("claim during a write:", got)
	}
	if got := f.call(other, "one", "claim", arg); got != unknown {
		t.Error(got)
	}
	want(t, f.call(cfg, "one", "lanes", `{}`), `"unresolved":false`)
	if got := f.call(cfg, "one", "release", `{}`); got != done {
		t.Error(got)
	}
	want(t, f.call(cfg, "one", "lanes", `{}`), `"holder":"self"`)
	lock.Close()
	got := f.call(cfg, "one", "lanes", `{}`)
	want(t, got, `"unresolved":true`)
	if strings.Contains(got, `"path"`) {
		t.Error(got)
	}

	// Only the leases of this label and principal end.
	for _, got := range []string{f.call(cfg, "two", "release", `{}`), f.call(other, "one", "release", `{}`)} {
		if got != done {
			t.Error(got)
		}
	}
	want(t, f.call(cfg, "one", "lanes", `{}`), `"holder":"self"`)
	f.call(cfg, "one", "release", `{}`)
	want(t, f.call(cfg, "one", "lanes", `{}`), `"holder":"none"`)
	want(t, f.call(cfg, "", "lanes", `{}`), `"holder":"none"`)
	for range 2 {
		want(t, f.call(cfg, "two", "claim", arg), `"unresolved":true,"taken_over":true`)
	}
	// A late release does not affect the new holder.
	f.call(cfg, "one", "release", `{}`)
	want(t, f.call(cfg, "two", "lanes", `{}`), `"holder":"self"`)
	// An ended lease stays with its holder until another claim, which wins.
	f.setLease(handle, -time.Minute)
	want(t, f.call(cfg, "two", "lanes", `{}`), `"holder":"self"`)
	want(t, f.call(cfg, "one", "lanes", `{}`), `"holder":"none"`)
	want(t, f.call(cfg, "one", "claim", arg), `"taken_over":true`)
}

// The claim cannot be confirmed if its record cannot be written.
func TestClaimNotWritten(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "")
	handle, arg := f.prepare(cfg, "one")
	// The new content of a record goes to this name first.
	if err := os.MkdirAll(filepath.Join(f.state, "workspaces", handle+".tmp", "full"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := f.call(cfg, "one", "claim", arg); got != `{"version":1,"outcome":"uncertain"}` {
		t.Error(got)
	}
}

// A claim or a listing of another process holds a lock only for a moment.
func TestShortLock(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "")
	handle, arg := f.prepare(cfg, "one")
	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	during := func(operation, arguments string) string {
		t.Helper()
		lock := mustLock(t, records, handle)
		timer := time.AfterFunc(20*time.Millisecond, func() { lock.Close() })
		got := f.call(cfg, "one", operation, arguments)
		if timer.Stop() {
			lock.Close()
		}
		return got
	}
	want(t, during("claim", arg), `"outcome":"ok"`)
	during("release", `{}`)
	want(t, f.call(cfg, "one", "lanes", `{}`), `"holder":"none"`)
	f.edit(handle, func(r map[string]any) { r["unresolved"] = true })
	want(t, during("lanes", `{}`), `"unresolved":true`)
}

// The record of another principal is not locked and not written.
func TestLanesLeavesForeignRecords(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	handle, _ := f.prepare(f.config("agent", ""), "one")
	f.setLease(handle, 2*time.Hour)
	want(t, f.call(f.config("second", ""), "one", "lanes", `{}`), `"lanes":[]`)
	if f.leaseEnd(handle).Before(time.Now().Add(time.Hour)) {
		t.Error("the lease was cut")
	}
}

// A directory with the same .git content is not the worktree.
func TestLanesReplacedDirectory(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "")
	handle, _ := f.prepare(cfg, "one")
	dir := filepath.Join(f.root, "work", handle)
	link, err := os.ReadFile(filepath.Join(dir, ".git"))
	// The old directory stays, so its inode is not used again.
	err = errors.Join(err, os.Rename(dir, dir+"-old"), os.Mkdir(dir, 0o700),
		os.WriteFile(filepath.Join(dir, ".git"), link, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	got := f.call(cfg, "one", "lanes", `{}`)
	want(t, got, handle)
	if strings.Contains(got, `"path"`) {
		t.Error(got)
	}
	// Nor is a link to the old directory.
	if err := errors.Join(os.RemoveAll(dir), os.Symlink(dir+"-old", dir)); err != nil {
		t.Fatal(err)
	}
	if got := f.call(cfg, "one", "lanes", `{}`); strings.Contains(got, `"path"`) {
		t.Error(got)
	}
	// Neither is remembered. The old directory resolves again.
	if err := errors.Join(os.Remove(dir), os.Rename(dir+"-old", dir)); err != nil {
		t.Fatal(err)
	}
	path := `"path":"` + dir + `"`
	want(t, f.call(cfg, "one", "lanes", `{}`), path)
	// A link in the place of the .git file is not followed.
	file := filepath.Join(dir, ".git")
	if err := errors.Join(os.Rename(file, dir+"-link"), os.Symlink(dir+"-link", file)); err != nil {
		t.Fatal(err)
	}
	if got := f.call(cfg, "one", "lanes", `{}`); strings.Contains(got, path) {
		t.Error(got)
	}
}

// A stop of the process ends a fetch that hangs.
func TestPrepareStopped(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	ctx, cancel := context.WithCancel(withHooks(t.Context(), f.hooks))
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
	t.Parallel()
	f := newParallelFixture(t)
	ctx := withHooks(t.Context(), f.hooks)
	for err, outcome := range map[error]string{
		workspace.ErrUnresolved: "uncertain",
		workspace.ErrUncertain:  "uncertain",
		// A wait for a lock that ran out of time is not a running write.
		fmt.Errorf("%w: %w", workspace.ErrUnavailable, store.ErrBusy): "refused backend_unavailable",
		store.ErrBusy: "refused busy",
	} {
		res := answerCtx(ctx, nil, err)
		if got := strings.TrimSpace(string(res.Outcome) + " " + string(res.Reason)); got != outcome {
			t.Error(err, got)
		}
	}
	want(t, f.log.String(), "pr-guard: backend: ")
}

func TestParallelClaims(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "")
	_, arg := f.prepare(cfg, "one")
	f.call(cfg, "one", "release", `{}`)
	replies := make(chan string)
	for _, session := range []string{"a", "b", "c", "d"} {
		go func() { replies <- f.call(cfg, session, "claim", arg) }()
	}
	won := 0
	for range 4 {
		switch got := <-replies; {
		case strings.Contains(got, `"outcome":"ok"`):
			won++
			want(t, got, `"taken_over":true`)
		case got != held && got != busy:
			t.Error(got)
		}
	}
	if won != 1 {
		t.Error("claims:", won)
	}
}

func TestLanesAllOrNothing(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "")
	handle, arg := f.prepare(cfg, "one")
	// The damaged one comes first in the order of the names.
	if later, _ := f.prepare(cfg, "one"); later < handle {
		handle, arg = later, `{"handle":"`+later+`"}`
	}
	// The directory is no longer the worktree, so it has no path.
	file := filepath.Join(f.root, "work", handle, ".git")
	link, err := os.ReadFile(file)
	if err == nil {
		link[0] = 'G' // The same length.
		err = os.WriteFile(file, link, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := f.call(cfg, "one", "lanes", `{}`); strings.Count(got, `"path"`) != 1 {
		t.Error(got)
	}
	// A repository that left the file keeps its workspaces in the list.
	cfg.Repositories[0].Alias = "renamed"
	want(t, f.call(cfg, "one", "lanes", `{}`), `"repositories":["renamed","sample"]`, handle)
	want(t, f.call(cfg, "one", "lanes", `{"repository":"renamed"}`), `"lanes":[]`)
	want(t, f.call(cfg, "one", "lanes", `{"repository":"sample"}`), `"repositories":["sample"]`, handle)
	want(t, f.call(cfg, "one", "lanes", `{"repository":"other"}`), `"not_found"`)
	lost := f.config("agent", "")
	lost.Principal = ""
	if got := f.call(lost, "one", "lanes", `{}`); got != refused {
		t.Error(got)
	}
	record := filepath.Join(f.state, "workspaces", handle+".json")
	sound, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	// Each change alone, on the sound record.
	for _, change := range []func(map[string]any){
		func(r map[string]any) { r["base"] = "main" },
		func(r map[string]any) { r["principal"] = "" },
		func(r map[string]any) { r["later"] = 1 },
	} {
		if err := os.WriteFile(record, sound, 0o600); err != nil {
			t.Fatal(err)
		}
		f.edit(handle, change)
		f.log.Reset()
		for operation, arguments := range map[string]string{"lanes": `{}`, "claim": arg} {
			if got := f.call(cfg, "one", operation, arguments); got != refused {
				t.Error(operation, got)
			}
		}
	}
	// The operator learns which record it is.
	line := "pr-guard: backend: cannot use the workspaces: record " + handle + ": "
	want(t, f.log.String(), line)
	f.log.Reset()
	// The other workspace is still released.
	if got := f.call(cfg, "one", "release", `{}`); got != refused {
		t.Error(got)
	}
	paths, _ := filepath.Glob(f.state + "/workspaces/*.json")
	released := 0
	for _, path := range paths {
		if data, _ := os.ReadFile(path); strings.Contains(string(data), `"holder":""`) {
			released++
		}
	}
	if released != 1 {
		t.Error("released:", released)
	}
	want(t, f.log.String(), line)
	if strings.Contains(f.log.String(), f.root) || strings.Contains(f.log.String(), marker) {
		t.Error("the operator line has a value:", f.log.String())
	}
}

// The first example of the configuration lists its workspaces.
func TestDocumentedConfig(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	page, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, _ := strings.Cut(string(page), "\n## Configuration file\n")
	_, block, _ = strings.Cut(block, "```toml\n")
	block, _, _ = strings.Cut(block, "```")
	cfg, _ := load(t, strings.Replace(block, "/var/lib/pr-guard", f.state, 1))
	want(t, f.call(cfg, "one", "lanes", `{}`), `"outcome":"ok"`, `"repositories":["sample"]`)
}

// The example configuration for writes is complete and loads.
func TestDocumentedWriteConfig(t *testing.T) {
	t.Parallel()
	page, err := os.ReadFile("../../docs/workspaces.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, _ := strings.Cut(string(page), "\n#### Publish\n")
	_, block, _ = strings.Cut(block, "```toml\n")
	block, _, _ = strings.Cut(block, "```")
	cfg, _ := load(t, block)
	if cfg.StateDir == "" || cfg.WorkspaceDir == "" || cfg.Principal == "" || cfg.Forge == nil ||
		cfg.Forge.WriteToken == nil || len(cfg.Repositories) != 1 || cfg.Repositories[0].SecretScan == "" {
		t.Errorf("not complete: %+v", cfg)
	}
}

// manual returns the sh blocks of a part of docs/workspaces.md, with the paths of f.
func (f *fixture) manual(heading, handle string) (blocks []string) {
	f.t.Helper()
	doc, err := os.ReadFile("../../docs/workspaces.md")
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
		f.t.Fatal("no commands in docs/workspaces.md below ", heading)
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
	t.Parallel()
	f := newParallelFixture(t)
	found := regexp.MustCompile(`'(\{.*\})'`).FindStringSubmatch(f.manual("### Workspaces", "")[0])
	if found == nil {
		t.Fatal("no request in docs/workspaces.md")
	}
	var out bytes.Buffer
	if err := Serve(f.config("agent", ""), strings.NewReader(found[1]), &out, f.watch); err != nil {
		t.Fatal(err)
	}
	want(t, out.String(), `"outcome":"ok"`)
}

// A changed configuration stops prepare until the command of the manual.
func TestRepairByHand(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "")
	handle, _ := f.prepare(cfg, "one")
	f.git("-C", filepath.Join("work", handle), "config", "user.name", "Example")
	want(t, f.call(cfg, "one", "prepare", `{"repository":"sample"}`), `"backend_unavailable"`)
	f.sh(f.manual("#### Keep the Git configuration", "")[0])
	f.prepare(cfg, "one")
}

// The commands of the manual remove a workspace and free its place. They run
// nothing that the agent can set.
func TestRemoveByHand(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "max_workspaces = 1\n")
	ran, program := filepath.Join(f.root, "ran"), filepath.Join(f.root, "program")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, killed := range []bool{false, true} {
		handle, _ := f.prepare(cfg, "one")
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
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "max_workspaces = 1\n")
	for arguments, reply := range map[string]string{
		`{"repository":"other"}`: `"reason":"not_found","field":"repository"`,
		`{}`:                     `"reason":"missing_field","field":"repository"`,
		`{"repository":"sample","base":"` + head + `"}`: `"reason":"stale_revision","field":"base"`,
	} {
		want(t, f.call(cfg, "one", "prepare", arguments), reply)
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
		if got := f.call(broken, session, "prepare", `{"repository":"sample"}`); got != refused {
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
	if got := f.call(cfg, "", "prepare", `{"repository":"other"}`); got != refused {
		t.Error(got)
	}
	f.prepare(cfg, "one")
	want(t, f.call(cfg, "one", "prepare", `{"repository":"sample"}`), `"requirements_not_met"`, `"field":"repository"`, "Retire a workspace")
	f.git("-C", "seed", "commit", "--quiet", "--amend", "--allow-empty", "-m", "other")
	f.git("-C", "seed", "push", "--quiet", "--force", "../owner/name.git", "main")
	want(t, f.call(f.config("agent", ""), "one", "prepare", `{"repository":"sample"}`), `"requirements_not_met"`, "rewritten")
}

func TestPerRepositoryWorkspaceDir(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	f.git("clone", "--quiet", "--bare", "seed", "owner/alpha.git")
	f.git("clone", "--quiet", "--bare", "seed", "owner/beta.git")
	f.git("clone", "--quiet", "--bare", "seed", "owner/gamma.git")

	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	cgiGit := &cgi.Handler{Path: bin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + f.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/repos/") {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Total-Count", "0")
			_, _ = w.Write([]byte("[]"))
			return
		}
		cgiGit.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	alphaWork := filepath.Join(f.root, "alpha-work")
	betaWork := filepath.Join(f.root, "beta-work")
	cfg, _ := load(t, "version = 1\nstate_dir = \""+f.state+"\"\nprincipal = \"agent\"\n"+
		"[forge]\nkind = \"forgejo\"\nurl = \""+srv.URL+"\"\ntoken = %TOKEN%\n"+
		"[[repositories]]\nalias = \"alpha\"\nrepository = \"owner/alpha\"\nworkspace_dir = \""+alphaWork+"\"\n"+
		"[[repositories]]\nalias = \"beta\"\nrepository = \"owner/beta\"\nworkspace_dir = \""+betaWork+"\"\n"+
		"[[repositories]]\nalias = \"gamma\"\nrepository = \"owner/gamma\"\n")

	f.log.Reset()
	if got := f.call(cfg, "one", "prepare", `{"repository":"gamma"}`); got != refused {
		t.Fatalf("gamma prepare: %s", got)
	}
	want(t, f.log.String(), "pr-guard: backend: prepare needs [forge], state_dir, workspace_dir and principal\n")

	prepRepo := func(alias, workDir string) string {
		t.Helper()
		got := f.call(cfg, "one", "prepare", `{"repository":"`+alias+`"}`)
		h := regexp.MustCompile(`work-[a-z0-9]+`).FindString(got)
		want(t, got, `"outcome":"ok"`, `"path":"`+filepath.Join(workDir, h)+`"`)
		if _, err := os.Stat(filepath.Join(workDir, h, ".git")); err != nil {
			t.Fatalf("%s worktree missing: %v", alias, err)
		}
		return h
	}
	alphaHandle := prepRepo("alpha", alphaWork)
	betaHandle := prepRepo("beta", betaWork)

	lanes := f.call(cfg, "one", "lanes", `{}`)
	want(t, lanes,
		`"handle":"`+alphaHandle+`"`, `"path":"`+filepath.Join(alphaWork, alphaHandle)+`"`,
		`"handle":"`+betaHandle+`"`, `"path":"`+filepath.Join(betaWork, betaHandle)+`"`,
	)

	for _, tc := range []struct {
		alias, handle string
	}{
		{"alpha", alphaHandle},
		{"beta", betaHandle},
	} {
		arg := `{"handle":"` + tc.handle + `"}`
		want(t, f.call(cfg, "one", "preview", arg), `"outcome":"ok"`)
		want(t, f.call(cfg, "one", "claim", arg), `"outcome":"ok"`)
		f.log.Reset()
		got := f.call(cfg, "one", "retire", arg)
		if !strings.Contains(got, `"outcome":"ok"`) {
			t.Logf("retire log: %s", f.log.String())
		}
		want(t, got, `"outcome":"ok"`, `"repository":"`+tc.alias+`"`)
	}
	for _, path := range []string{filepath.Join(alphaWork, alphaHandle), filepath.Join(betaWork, betaHandle)} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("left %s: %v", path, err)
		}
	}
	want(t, f.call(cfg, "one", "lanes", `{}`), `"lanes":[]`)

	// Mixed-root: top-level default workspace_dir + alpha override + beta inheriting default.
	defaultWork := filepath.Join(f.root, "default-work")
	mixedCfg, _ := load(t, "version = 1\nstate_dir = \""+f.state+"\"\nworkspace_dir = \""+defaultWork+"\"\nprincipal = \"agent\"\n"+
		"[forge]\nkind = \"forgejo\"\nurl = \""+srv.URL+"\"\ntoken = %TOKEN%\n"+
		"[[repositories]]\nalias = \"alpha\"\nrepository = \"owner/alpha\"\nworkspace_dir = \""+alphaWork+"\"\n"+
		"[[repositories]]\nalias = \"beta\"\nrepository = \"owner/beta\"\n")
	prepIn := func(alias, workDir string) string {
		t.Helper()
		got := f.call(mixedCfg, "one", "prepare", `{"repository":"`+alias+`"}`)
		h := regexp.MustCompile(`work-[a-z0-9]+`).FindString(got)
		want(t, got, `"outcome":"ok"`, `"path":"`+filepath.Join(workDir, h)+`"`)
		if _, err := os.Stat(filepath.Join(workDir, h, ".git")); err != nil {
			t.Fatalf("%s mixed worktree missing: %v", alias, err)
		}
		return h
	}
	mixedAlpha := prepIn("alpha", alphaWork)
	mixedBeta := prepIn("beta", defaultWork)
	want(t, f.call(mixedCfg, "one", "lanes", `{}`),
		`"handle":"`+mixedAlpha+`"`, `"path":"`+filepath.Join(alphaWork, mixedAlpha)+`"`,
		`"handle":"`+mixedBeta+`"`, `"path":"`+filepath.Join(defaultWork, mixedBeta)+`"`,
	)
	for _, tc := range []struct {
		alias, handle string
	}{
		{"alpha", mixedAlpha},
		{"beta", mixedBeta},
	} {
		arg := `{"handle":"` + tc.handle + `"}`
		want(t, f.call(mixedCfg, "one", "preview", arg), `"outcome":"ok"`)
		want(t, f.call(mixedCfg, "one", "claim", arg), `"outcome":"ok"`)
		f.log.Reset()
		got := f.call(mixedCfg, "one", "retire", arg)
		if !strings.Contains(got, `"outcome":"ok"`) {
			t.Logf("mixed retire log: %s", f.log.String())
		}
		want(t, got, `"outcome":"ok"`, `"repository":"`+tc.alias+`"`)
	}
	want(t, f.call(mixedCfg, "one", "lanes", `{}`), `"lanes":[]`)
}

func TestLanesFilterAndCompact(t *testing.T) {
	t.Parallel()
	f := newParallelFixture(t)
	cfg := f.config("agent", "")
	handle, arg := f.prepare(cfg, "one")
	want(t, f.call(cfg, "one", "lanes", `{"holder":"self"}`), `"handle":"`+handle+`"`, `"path":"`)
	want(t, f.call(cfg, "one", "lanes", `{"holder":"other"}`), `"lanes":[]`)
	want(t, f.call(cfg, "one", "lanes", `{"holder":"none"}`), `"lanes":[]`)
	want(t, f.call(cfg, "two", "lanes", `{"holder":"other"}`), `"handle":"`+handle+`"`)
	want(t, f.call(cfg, "two", "lanes", `{"holder":"self"}`), `"lanes":[]`)
	compact := f.call(cfg, "one", "lanes", `{"holder":"self","compact":true}`)
	want(t, compact, `"handle":"`+handle+`"`)
	if strings.Contains(compact, `"path":`) {
		t.Errorf("compact lanes leaked path: %s", compact)
	}
	want(t, f.call(cfg, "one", "release", arg), `"outcome":"ok"`)
	want(t, f.call(cfg, "one", "lanes", `{"holder":"none"}`), `"handle":"`+handle+`"`)
	want(t, f.call(cfg, "one", "lanes", `{"holder":"self"}`), `"lanes":[]`)
	want(t, f.call(cfg, "one", "lanes", `{"holder":"other"}`), `"lanes":[]`)
}

func TestFixtureGitIgnoresProxyEnv(t *testing.T) {
	got := withoutProxyEnv([]string{
		"PATH=/usr/bin",
		"HTTP_PROXY=http://127.0.0.1:1",
		"Http_Proxy=http://127.0.0.1:1",
		"https_proxy=http://127.0.0.1:1",
		"All_Proxy=http://127.0.0.1:1",
		"NO_PROXY=localhost",
		"no_proxy=127.0.0.1",
		"KEEP_ME=1",
	})
	if !slices.Equal(got, []string{"PATH=/usr/bin", "KEEP_ME=1"}) {
		t.Fatalf("withoutProxyEnv() = %q, want [PATH=/usr/bin KEEP_ME=1]", got)
	}
	// Do not call t.Parallel(): t.Setenv mutates process state.
	for _, key := range []string{
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY",
		"http_proxy", "https_proxy", "all_proxy",
	} {
		t.Setenv(key, "http://127.0.0.1:1")
	}
	for _, key := range []string{"NO_PROXY", "no_proxy"} {
		t.Setenv(key, "")
	}
	cfgPath := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfgPath, []byte("[http]\n\tproxy = http://127.0.0.1:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfgPath)
	f := newFixture(t)
	f.git("-C", "seed", "fetch", "--quiet", f.url+"/owner/name.git", "main")
}
