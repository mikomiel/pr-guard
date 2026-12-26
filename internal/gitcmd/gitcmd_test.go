//go:build unix

package gitcmd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/sandbox"
)

// fixture is a private clone with one workspace. The marker file and the request
// count show what a vector did.
type fixture struct {
	t                    *testing.T
	root, marker, script string // The script writes the marker, then copies its input.
	clone, work          Repo
	runner               *Runner
	gitPath              string
	forge, other         string        // Nothing may reach other.
	requests             *atomic.Int32 // Of other.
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
	f := &fixture{t: t, root: root, runner: r, gitPath: path, requests: new(atomic.Int32)}
	f.marker, f.script = f.path("marker"), f.path("run.sh")
	f.write(f.script, "#!/bin/sh\necho ran >>'"+f.marker+"'\ncat\n")
	seed, clone, work := f.path("seed"), f.path("clone.git"), f.path("work")
	f.git(root, "init", "--quiet", "--template=", "--initial-branch=main", seed)
	f.write(filepath.Join(seed, "note"), "one\n")
	f.git(seed, "add", ".")
	f.git(seed, "commit", "--quiet", "-m", "base")
	f.git(root, "clone", "--quiet", "--bare", "--template=", seed, clone)
	f.git(clone, "worktree", "add", "--quiet", "--detach", work)
	f.clone = Repo{Dir: clone}
	f.work = Repo{Dir: clone, GitDir: filepath.Join(clone, "worktrees", "work"), WorkTree: work}

	refuse := func(count *atomic.Int32) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			count.Add(1)
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	f.forge, f.other = refuse(new(atomic.Int32))+"/repo.git", refuse(f.requests)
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

func (f *fixture) run(repo Repo, args ...string) (string, error) {
	out, err := f.runner.Run(f.t.Context(), Command{Repo: repo, Args: args})
	return string(out), err
}

func (f *fixture) ran() bool { return exists(f.marker) || f.requests.Load() > 0 }

func (f *fixture) reset() {
	os.Remove(f.marker)
	f.requests.Store(0)
}

// Each vector first works with plain Git, so the refusal is what stops it.
func TestCloneConfigurationRefused(t *testing.T) {
	status := []string{"status", "--porcelain"}
	edit := func(f *fixture) { f.write(filepath.Join(f.work.WorkTree, "note"), "two\n") }
	for _, test := range []struct {
		name    string
		bare    bool // Run in the clone, not in the workspace.
		prepare func(f *fixture, set func(key, value string)) []string
	}{
		{"hooks path", true, func(f *fixture, set func(string, string)) []string {
			f.write(f.path("hooks/reference-transaction"), "#!/bin/sh\n"+f.script+"\n")
			set("core.hooksPath", f.path("hooks"))
			return []string{"update-ref", "refs/heads/new", "HEAD"}
		}},
		{"fsmonitor", false, func(f *fixture, set func(string, string)) []string {
			set("core.fsmonitor", f.script)
			return status
		}},
		{"credential helper", true, func(f *fixture, set func(string, string)) []string {
			set("credential.helper", "!"+f.script+" </dev/null")
			return []string{"ls-remote", f.forge}
		}},
		{"SSH command", true, func(f *fixture, set func(string, string)) []string {
			set("core.sshCommand", f.script+" </dev/null;false")
			return []string{"ls-remote", "ssh://127.0.0.1/repo.git"}
		}},
		{"URL rewriting", true, func(f *fixture, set func(string, string)) []string {
			set("url."+f.other+"/.insteadOf", strings.TrimSuffix(f.forge, "repo.git"))
			return []string{"ls-remote", f.forge}
		}},
		{"remote named like the URL", true, func(f *fixture, set func(string, string)) []string {
			set("remote."+f.forge+".url", f.other+"/repo.git")
			return []string{"ls-remote", f.forge}
		}},
		{"proxy", true, func(f *fixture, set func(string, string)) []string {
			set("http.proxy", f.other)
			return []string{"ls-remote", "http://forge.invalid/repo.git"}
		}},
		{"filter", false, func(f *fixture, set func(string, string)) []string {
			set("filter.x.clean", f.script)
			f.write(filepath.Join(f.work.WorkTree, ".gitattributes"), "* filter=x\n")
			edit(f)
			return status
		}},
		{"external diff", false, func(f *fixture, set func(string, string)) []string {
			set("diff.external", f.script)
			edit(f)
			return []string{"diff"}
		}},
		{"textconv", false, func(f *fixture, set func(string, string)) []string {
			set("diff.x.textconv", f.script)
			f.write(filepath.Join(f.work.WorkTree, ".gitattributes"), "note diff=x\n")
			edit(f)
			return []string{"diff"}
		}},
		{"signing", false, func(f *fixture, set func(string, string)) []string {
			set("commit.gpgSign", "true")
			set("gpg.program", f.script)
			return []string{"commit", "--allow-empty", "-m", "x"}
		}},
		{"merge driver", true, func(f *fixture, set func(string, string)) []string {
			set("merge.x.driver", f.script)
			set("merge.default", "x")
			work := f.work.WorkTree
			for _, side := range []string{"ours", "theirs"} {
				f.git(work, "checkout", "--quiet", "--detach", "main")
				f.write(filepath.Join(work, "note"), side)
				f.git(work, "commit", "--quiet", "--all", "-m", side)
				f.git(work, "branch", side)
			}
			return []string{"merge-tree", "--write-tree", "ours", "theirs"}
		}},
		{"include", false, func(f *fixture, set func(string, string)) []string {
			f.write(f.path("included"), "[core]\nfsmonitor = "+f.script+"\n")
			set("include.path", f.path("included"))
			return status
		}},
		{"worktree configuration", false, func(f *fixture, set func(string, string)) []string {
			set("extensions.worktreeConfig", "true")
			// Git asks for this when a bare clone uses worktree configuration.
			f.git(f.work.WorkTree, "config", "--worktree", "core.bare", "false")
			f.git(f.work.WorkTree, "config", "--worktree", "core.fsmonitor", f.script)
			return status
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			args := test.prepare(f, func(key, value string) { f.git(f.clone.Dir, "config", "--replace-all", key, value) })
			repo, dir := f.work, f.work.WorkTree
			if test.bare {
				repo, dir = f.clone, f.clone.Dir
			}
			f.reset()
			f.plain(dir, args...) // It can fail after the effect.
			if !f.ran() {
				t.Fatal("the vector has no effect with plain Git")
			}
			f.plain(f.clone.Dir, "update-ref", "-d", "refs/heads/new")
			f.reset()
			if _, err := f.run(repo, args...); !errors.Is(err, ErrUnsafe) {
				t.Errorf("err = %v, want ErrUnsafe", err)
			}
			if f.ran() {
				t.Error("the vector had an effect")
			}
		})
	}
}

func TestCloneFilesRefused(t *testing.T) {
	for _, name := range refused {
		f := newFixture(t)
		f.write(filepath.Join(f.clone.Dir, name), "")
		if _, err := f.run(f.work, "status"); !errors.Is(err, ErrUnsafe) {
			t.Errorf("%s: err = %v, want ErrUnsafe", name, err)
		}
	}
}

func TestHooksOfTheCloneDoNotRun(t *testing.T) {
	f := newFixture(t)
	for _, hook := range []string{"reference-transaction", "post-checkout"} {
		f.write(filepath.Join(f.clone.Dir, "hooks", hook), "#!/bin/sh\n"+f.script+"\n")
	}
	if _, err := f.run(f.clone, "worktree", "add", "--quiet", "--detach", f.path("second"), "main"); err != nil {
		t.Fatal(err)
	}
	if f.ran() || !exists(f.path("second/note")) {
		t.Error("a hook ran, or the checkout is empty")
	}
	if f.git(f.clone.Dir, "update-ref", "refs/heads/new", "main"); !f.ran() {
		t.Fatal("the hooks have no effect with plain Git")
	}
}

// A clone that the runner makes itself has only allowed keys and files.
func TestOwnCloneIsAccepted(t *testing.T) {
	f := newFixture(t)
	clone := f.path("own.git")
	if _, err := f.run(Repo{}, "clone", "--quiet", "--bare", f.path("seed"), clone); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run(Repo{Dir: clone}, "rev-parse", "--verify", "main"); err != nil {
		t.Error(err)
	}
}

// Allowed keys and files of a workspace must not hide a change.
func TestChangesStayVisible(t *testing.T) {
	f := newFixture(t)
	f.git(f.clone.Dir, "config", "core.filemode", "false")
	note := filepath.Join(f.work.WorkTree, "note")
	// The file is executable in the commit.
	if err := os.Chmod(note, 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := f.run(f.work, "status", "--porcelain"); err != nil || out != " M note\n" {
		t.Errorf("mode change: %q, %v", out, err)
	}
	f.write(note, "one\r\n")
	f.write(filepath.Join(f.work.WorkTree, ".gitattributes"), "note text eol=crlf\n")
	raw := f.git(f.work.WorkTree, "hash-object", "--no-filters", "note")
	if f.git(f.work.WorkTree, "hash-object", "note") == raw {
		t.Fatal("the attribute does not change what plain Git reads")
	}
	if out, err := f.run(f.work, "hash-object", "note"); err != nil || out != raw+"\n" {
		t.Errorf("content: %q, %v, want %s", out, err, raw)
	}
}

func TestReplaceRefsDoNotCount(t *testing.T) {
	f := newFixture(t)
	head := f.git(f.clone.Dir, "rev-parse", "main")
	other := f.git(f.clone.Dir, "commit-tree", "-m", "replacement", "main^{tree}")
	f.git(f.clone.Dir, "replace", head, other)
	if out, err := f.run(f.clone, "cat-file", "commit", head); err != nil || !strings.HasSuffix(out, "\nbase\n") {
		t.Errorf("commit = %q, %v", out, err)
	}
}

// A submodule can become a file. That is a change to show, not a repository.
func TestFileAtASubmodulePath(t *testing.T) {
	f := newFixture(t)
	work := f.work.WorkTree
	head := f.git(f.clone.Dir, "rev-parse", "main")
	for _, path := range []string{"sub", "dir/sub"} {
		f.git(work, "update-index", "--add", "--cacheinfo", "160000,"+head+","+path)
	}
	f.write(filepath.Join(work, "sub"), "file\n")
	f.write(filepath.Join(work, "dir"), "file\n") // Above the second path.
	out, err := f.run(f.work, "status", "--porcelain", "--untracked-files=no")
	if want := "AD dir/sub\nAT sub\n"; err != nil || out != want {
		t.Errorf("status = %q, %v, want %q", out, err, want)
	}
}

// A commit-graph file can give a commit other parents than its object has.
func TestCommitGraphDoesNotCount(t *testing.T) {
	f := newFixture(t)
	work := f.work.WorkTree
	for _, message := range []string{"bad", "mid", "good"} {
		f.git(work, "commit", "--quiet", "--allow-empty", "-m", message)
	}
	base, mid, head := f.git(work, "rev-parse", "HEAD~3"), f.git(work, "rev-parse", "HEAD~1"), f.git(work, "rev-parse", "HEAD")
	object := filepath.Join(f.clone.Dir, "objects", mid[:2], mid[2:])
	real, err := os.ReadFile(object)
	if err != nil {
		t.Fatal(err)
	}
	// Write the graph while the object names base as its parent, then put it back.
	lie := f.git(work, "commit-tree", "-p", base, "-m", "mid", "HEAD^{tree}")
	forged, err := os.ReadFile(filepath.Join(f.clone.Dir, "objects", lie[:2], lie[2:]))
	if err != nil {
		t.Fatal(err)
	}
	replace := func(content []byte) {
		if err := errors.Join(os.Remove(object), os.WriteFile(object, content, 0400)); err != nil {
			t.Fatal(err)
		}
	}
	f.git(f.clone.Dir, "update-ref", "refs/heads/new", head)
	replace(forged)
	f.git(f.clone.Dir, "commit-graph", "write", "--reachable")
	replace(real)
	args := []string{"log", "--format=%s", base + ".." + head}
	if out := f.git(f.clone.Dir, args...); out != "good\nmid" {
		t.Fatalf("the file has no effect with plain Git: %q", out)
	}
	if out, err := f.run(f.clone, args...); err != nil || out != "good\nmid\nbad\n" {
		t.Errorf("log = %q, %v", out, err)
	}
}

func TestChangedGitFileIsNotFollowed(t *testing.T) {
	f := newFixture(t)
	other := f.path("elsewhere")
	f.git(f.root, "init", "--quiet", "--template=", other)
	f.git(other, "config", "core.fsmonitor", f.script)
	f.write(filepath.Join(f.work.WorkTree, ".git"), "gitdir: "+other+"/.git\n")
	f.write(filepath.Join(f.work.GitDir, "commondir"), other+"/.git\n")
	out, err := f.run(f.work, "rev-parse", "--absolute-git-dir", "HEAD")
	if want := f.work.GitDir + "\n" + f.git(f.clone.Dir, "rev-parse", "main") + "\n"; err != nil || out != want {
		t.Errorf("out = %q, %v, want %q", out, err, want)
	}
	if _, err := f.run(f.work, "status"); err != nil || f.ran() {
		t.Errorf("status: %v, ran = %v", err, f.ran())
	}
}

func TestRepositoryInASubmodule(t *testing.T) {
	f := newFixture(t)
	work := f.work.WorkTree
	sub := filepath.Join(work, "sub")
	f.git(f.root, "clone", "--quiet", "--template=", f.path("seed"), sub)
	f.git(work, "update-index", "--add", "--cacheinfo", "160000,"+f.git(sub, "rev-parse", "HEAD")+",sub")
	f.write(filepath.Join(sub, ".git/info/attributes"), "* filter=x\n")
	f.git(sub, "config", "filter.x.clean", f.script)
	f.write(filepath.Join(sub, "note"), "two\n")
	if f.git(work, "status"); !f.ran() {
		t.Fatal("the vector has no effect with plain Git")
	}
	f.reset()
	for _, args := range [][]string{{"status"}, {"add", "--all"}} {
		if _, err := f.run(f.work, args...); !errors.Is(err, ErrUnsafe) || f.ran() {
			t.Errorf("%v: %v, ran = %v", args, err, f.ran())
		}
	}
	// A repository that appears after the check is not entered either.
	for _, args := range [][]string{{"status"}, {"diff"}, {"diff-files"}, {"diff-index", "HEAD"}, {"update-index", "--add", "--remove", "--", "sub", "note"}} {
		if _, err := f.runner.exec(t.Context(), Command{Repo: f.work, Args: args}); err != nil || f.ran() {
			t.Errorf("%v without the check: %v, ran = %v", args, err, f.ran())
		}
	}
}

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
	_, err := f.runner.Run(t.Context(), Command{Repo: f.clone, Args: []string{"ls-remote", "ssh://127.0.0.1/repo.git"},
		Config: []string{"core.sshCommand=false"}})
	if err == nil || f.ran() {
		t.Errorf("SSH command: %v, ran = %v", err, f.ran())
	}
	for _, alias := range []string{"x", "y", "z"} {
		var exit *ExitError
		if _, err := f.run(f.work, alias); !errors.As(err, &exit) || f.ran() {
			t.Errorf("alias %s: %v, ran = %v", alias, err, f.ran())
		}
	}
	if out, err := f.run(f.work, "rev-parse", "--absolute-git-dir"); err != nil || out != f.work.GitDir+"\n" {
		t.Errorf("out = %q, %v", out, err)
	}
}

func TestErrorsHaveNoSecrets(t *testing.T) {
	f := newFixture(t)
	const secret = "synthetic-secret"
	check := func(err error) {
		t.Helper()
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("err = %v", err)
		}
	}
	_, err := f.runner.Run(t.Context(), Command{Repo: f.clone, Args: []string{"rev-parse", "--verify", secret},
		Config: []string{"x.y=" + secret}, Env: []string{"TOKEN=" + secret}})
	check(err)
	f.git(f.clone.Dir, "config", "url.https://"+secret+"@example.com/.insteadOf", "x:")
	_, err = f.run(f.clone, "rev-parse", "HEAD")
	check(err)
}

func TestCutOutputIsAnError(t *testing.T) {
	f := newFixture(t)
	out, err := f.runner.Run(t.Context(), Command{Repo: f.clone, Args: []string{"cat-file", "commit", "main"}, MaxOutput: 8})
	if !errors.Is(err, ErrOutputTooLarge) || out != nil {
		t.Errorf("out = %q, %v", out, err)
	}
}

func TestIndex(t *testing.T) {
	f := newFixture(t)
	index := filepath.Join(f.work.GitDir, "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	// New times make a plain status write the index again.
	old := time.Unix(1_000_000_000, 0)
	if err := os.Chtimes(filepath.Join(f.work.WorkTree, "note"), old, old); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"status", "diff"} {
		if _, err := f.run(f.work, command); err != nil {
			t.Fatal(err)
		}
	}
	if after, err := os.ReadFile(index); err != nil || string(after) != string(before) {
		t.Errorf("a read wrote the index: %v", err)
	}
	f.write(index+".lock", "held")
	for _, command := range []string{"status", "add"} {
		if _, err := f.run(f.work, command, "."); !errors.Is(err, ErrIndexLocked) {
			t.Errorf("%s: %v", command, err)
		}
	}
	if held, err := os.ReadFile(index + ".lock"); err != nil || string(held) != "held" {
		t.Errorf("lock = %q, %v", held, err)
	}
}

func TestNoMaintenance(t *testing.T) {
	f := newFixture(t)
	trace := f.path("trace")
	_, err := f.runner.Run(t.Context(), Command{Repo: f.work, Args: []string{"commit", "--quiet", "--allow-empty", "-m", "x"},
		Env: append([]string{"GIT_TRACE2_EVENT=" + trace}, identity...)})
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

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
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

func TestStopEndsTheGroup(t *testing.T) {
	f := newFixture(t)
	hooks, pids := f.hook()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := f.runner.Run(ctx, blocked(f.work, hooks))
		done <- err
	}()
	waitFor(t, "hook", func() bool { return exists(pids) })
	if !exists(filepath.Join(f.work.GitDir, "index.lock")) {
		t.Fatal("Git holds no lock")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	f.gone(pids)
}

// Git waits for an alias, and the alias keeps the output of Git open.
func TestStopWithOpenOutput(t *testing.T) {
	f := newFixture(t)
	hooks, pids := f.hook()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := f.runner.Run(ctx, Command{Repo: f.work, Args: []string{"x"},
			Config: []string{"alias.x=!'" + hooks + "/pre-commit'"}})
		done <- err
	}()
	waitFor(t, "alias", func() bool { return exists(pids) })
	cancel()
	start := time.Now()
	err := <-done
	// The script sleeps 60 seconds.
	if !errors.Is(err, context.Canceled) || time.Since(start) > 30*time.Second {
		t.Errorf("err = %v after %v", err, time.Since(start))
	}
	f.gone(pids)
}

func TestTimeLimit(t *testing.T) {
	f := newFixture(t)
	hooks, _ := f.hook()
	f.runner.limit = 3 * time.Second
	if _, err := f.runner.Run(t.Context(), blocked(f.work, hooks)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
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
		if _, err := r.Run(ctx, blocked(repo, filepath.Join(root, "hooks"))); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		return
	}
	f := newFixture(t)
	_, pids := f.hook()
	backend := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBackendSIGTERM$")
	backend.Env = append(os.Environ(), "GITCMD_TEST_BACKEND="+f.root, "GITCMD_TEST_GIT="+f.gitPath)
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
