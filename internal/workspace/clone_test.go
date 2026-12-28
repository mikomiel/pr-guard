//go:build linux || darwin

package workspace

import (
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
)

const (
	testToken = "synthetic-token-1234"
	targetRef = "refs/pr-guard/target/main"
)

var testHeader = base64.StdEncoding.EncodeToString([]byte("x-access-token:" + testToken))

// forgeFixture serves the repository repo.git to requests with the token.
type forgeFixture struct {
	*fixture
	seed, state, log string
	remote           Remote
	fail             atomic.Bool
}

func newForge(t *testing.T) *forgeFixture {
	t.Helper()
	f := &forgeFixture{fixture: newFixture(t)}
	root := filepath.Dir(f.repo.Dir)
	f.seed, f.state, f.log = filepath.Join(root, "seed"), filepath.Join(root, "state"), filepath.Join(root, "git.log")
	f.plain(root, "clone", "--quiet", "--bare", "--template=", f.seed, filepath.Join(root, "repo.git"))
	bin, err := exec.LookPath("git")
	f.do(err)
	backend := &cgi.Handler{Path: bin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Basic "+testHeader || strings.Contains(r.URL.String(), testToken):
			w.WriteHeader(http.StatusUnauthorized)
		case f.fail.Load():
			w.WriteHeader(http.StatusInternalServerError)
		default:
			backend.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)

	file := filepath.Join(root, "token")
	f.do(os.WriteFile(file, []byte(testToken), 0600))
	token, err := secret.Read(t.Context(), secret.Source{File: file})
	f.do(err)
	f.remote = Remote{Alias: "sample", URL: server.URL + "/repo.git", Branch: "main", Token: token}
	// This Git writes its arguments, the first key from the environment and
	// whether it got a file to keep to the log.
	shim := filepath.Join(root, "git")
	f.do(os.WriteFile(shim, []byte("#!/bin/sh\n{ true >&3; } 2>/dev/null && kept=keeps\necho \"$@\" $GIT_CONFIG_KEY_0 $kept >>'"+f.log+"'\nexec '"+bin+"' \"$@\"\n"), 0700))
	f.git, err = gitcmd.New(shim)
	f.do(err)
	return f
}

func (f *forgeFixture) fetch(ctx context.Context) (gitcmd.Repo, string, error) {
	return FetchTarget(ctx, f.git, f.state, f.remote)
}

func (f *forgeFixture) output(dir string, args ...string) string {
	f.t.Helper()
	out, err := f.command(dir, args...).Output()
	f.do(err)
	return strings.TrimSpace(string(out))
}

// push adds a commit to the branch of the forge, or replaces its last one.
func (f *forgeFixture) push(args ...string) string {
	f.t.Helper()
	f.plain(f.seed, append([]string{"commit", "--quiet", "--allow-empty", "-m", "next"}, args...)...)
	f.plain(f.seed, "push", "--quiet", "--force", "../repo.git", "main")
	return f.output(f.seed, "rev-parse", "main")
}

// want checks a fetch that succeeds.
func (f *forgeFixture) want(tip string) gitcmd.Repo {
	f.t.Helper()
	repo, got, err := f.fetch(f.t.Context())
	if err != nil || got != tip || f.output(repo.Dir, "rev-parse", targetRef) != tip {
		f.t.Fatalf("got %q, %v, want %s", got, err, tip)
	}
	return repo
}

// refused checks a fetch that fails, and that its error tells nothing private.
func (f *forgeFixture) refused(ctx context.Context) error {
	f.t.Helper()
	repo, tip, err := f.fetch(ctx)
	if err == nil || tip != "" || repo != (gitcmd.Repo{}) {
		f.t.Fatalf("got %q, %v", tip, err)
	}
	for _, private := range []string{testToken, testHeader, "127.0.0.1", filepath.Dir(f.state)} {
		if strings.Contains(err.Error(), private) {
			f.t.Fatalf("the error holds private text: %v", err)
		}
	}
	return err
}

func TestFetchTarget(t *testing.T) {
	f := newForge(t)
	trace := filepath.Join(filepath.Dir(f.state), "trace")
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	defer proxy.Close()
	t.Setenv("GIT_TRACE", trace)
	t.Setenv("GIT_TRACE_CURL", trace)
	t.Setenv("http_proxy", proxy.URL)
	f.plain(f.seed, "tag", "v1")
	f.plain(f.seed, "push", "--quiet", "../repo.git", "v1")

	first := f.output(f.seed, "rev-parse", "main")
	repo := f.want(first)
	f.want(first) // Up to date.
	f.want(f.push())
	if _, err := os.Stat(trace); !errors.Is(err, fs.ErrNotExist) || proxied.Load() != 0 {
		t.Errorf("a variable of the caller had an effect: %v, %d", err, proxied.Load())
	}
	if refs := f.output(repo.Dir, "for-each-ref", "--format=%(refname)"); refs != targetRef {
		t.Errorf("refs = %q", refs)
	}
	args, err := os.ReadFile(f.log)
	f.do(err)
	if strings.Contains(string(args), testToken) || strings.Contains(string(args), testHeader) {
		t.Error("the token is in the arguments of Git")
	}
	if !strings.Contains(string(args), "http."+f.remote.URL+".extraHeader") {
		t.Error("the header is not limited to the URL")
	}
	// The commands that write into the clone keep its lock.
	for line := range strings.Lines(string(args)) {
		writes := strings.Contains(line, " init --quiet ") || strings.Contains(line, " fetch --porcelain ")
		if writes && !strings.HasSuffix(line, " keeps\n") {
			t.Error("no lock for:", line)
		}
	}
	f.do(filepath.WalkDir(f.state, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if strings.Contains(string(content), testToken) || strings.Contains(string(content), testHeader) {
			t.Error("the token is in", path)
		}
		return err
	}))

	// The clone is checked before each use, and must be a directory.
	f.plain(repo.Dir, "config", "remote.origin.url", "x")
	if err := f.refused(t.Context()); !errors.Is(err, gitcmd.ErrUnsafe) {
		t.Errorf("err = %v", err)
	}
	f.do(os.RemoveAll(repo.Dir))
	f.do(os.Symlink(f.repo.Dir, repo.Dir))
	f.refused(t.Context())
}

func TestFetchRedirect(t *testing.T) {
	f := newForge(t)
	var requests atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer other.Close()
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer forge.Close()
	f.remote.URL = forge.URL + "/repo.git"
	f.refused(t.Context())
	if requests.Load() != 0 {
		t.Error("the other server got a request")
	}
}

func TestFetchRewrittenAndFailed(t *testing.T) {
	f := newForge(t)
	old := f.output(f.seed, "rev-parse", "main")
	repo := f.want(old)

	// A ref that Git cannot write is not a rewritten branch.
	next := f.push()
	lock := filepath.Join(repo.Dir, targetRef+".lock")
	f.do(os.Mkdir(lock, 0700)) // A file would be removed as a leftover.
	var rewritten *RewrittenError
	if err := f.refused(t.Context()); errors.As(err, &rewritten) {
		t.Errorf("err = %v", err)
	}
	f.do(os.Remove(lock))
	f.want(next)

	f.fail.Store(true)
	f.refused(t.Context())
	f.fail.Store(false)

	f.push("--amend", "-m", "other")
	for range 2 {
		if err := f.refused(t.Context()); !errors.As(err, &rewritten) || rewritten.Branch != "main" {
			t.Errorf("err = %v", err)
		}
	}
	if got := f.output(repo.Dir, "rev-parse", targetRef); got != next {
		t.Errorf("the ref moved to %s", got)
	}
}

func TestFetchRefusedRemote(t *testing.T) {
	f := newForge(t)
	good := f.remote
	for name, change := range map[string]func(r *Remote){
		"plain HTTP":   func(r *Remote) { r.URL = "http://forge.invalid/repo.git" },
		"file":         func(r *Remote) { r.URL = "file://localhost/repo.git" },
		"user":         func(r *Remote) { r.URL = "https://user@forge.invalid/repo.git" },
		"query":        func(r *Remote) { r.URL += "?a=b" },
		"no branch":    func(r *Remote) { r.Branch = "" },
		"wildcard":     func(r *Remote) { r.Branch = "*" },
		"two refs":     func(r *Remote) { r.Branch = "main:x" },
		"no token":     func(r *Remote) { r.Token = secret.Token{} },
		"parent path":  func(r *Remote) { r.Branch = "../x" },
		"no directory": func(r *Remote) { r.Alias = "../x" },
	} {
		f.remote = good
		change(&f.remote)
		f.refused(t.Context())
		if _, err := os.Stat(f.log); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(name, "ran Git")
		}
	}
	// A Git that cannot start: the error of the system names its path.
	f.remote = good
	git, err := gitcmd.New(filepath.Join(filepath.Dir(f.state), "missing"))
	f.do(err)
	f.git = git
	f.refused(t.Context())
}

func TestFetchWaitsForTheLock(t *testing.T) {
	f := newForge(t)
	locks, err := store.Open(f.state, "clones")
	f.do(err)
	defer locks.Close()
	lock, err := locks.Lock("sample")
	f.do(err)
	leftover := filepath.Join(f.state, "clones", "sample.new-1")
	f.do(os.Mkdir(leftover, 0700))

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := f.refused(ctx); !errors.Is(err, store.ErrBusy) {
		t.Errorf("err = %v", err)
	}
	f.do(func() error { _, err := os.Stat(leftover); return err }())
	f.do(lock.Close())

	tip := f.output(f.seed, "rev-parse", "main")
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if _, got, err := f.fetch(t.Context()); err != nil || got != tip {
				t.Errorf("got %q, %v", got, err)
			}
		})
	}
	wg.Wait()
}

// A worktree of the clone can use a local branch with the name of the target.
func TestFetchBesideAWorktree(t *testing.T) {
	f := newForge(t)
	tip := f.output(f.seed, "rev-parse", "main")
	repo := f.want(tip)
	work := filepath.Join(filepath.Dir(f.state), "agent")
	f.plain(repo.Dir, "worktree", "add", "--quiet", "-b", "main", work, tip)
	f.plain(work, "commit", "--quiet", "--allow-empty", "-m", "own")
	f.want(f.push())
}

// Git takes a Unicode space in a branch name.
func TestFetchUnicodeSpaceBranch(t *testing.T) {
	f := newForge(t)
	f.remote.Branch = "a\u00a0b"
	f.plain(f.seed, "push", "--quiet", "../repo.git", "main:"+f.remote.Branch)
	want := f.output(f.seed, "rev-parse", "main")
	for range 2 {
		if _, tip, err := f.fetch(t.Context()); err != nil || tip != want {
			t.Fatalf("got %q, %v", tip, err)
		}
	}
}

func TestFetchTimeLimit(t *testing.T) {
	f := newForge(t)
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer hang.Close()
	defer close(release)
	defer func(limit time.Duration) { fetchLimit = limit }(fetchLimit)
	fetchLimit, f.remote.URL = time.Second, hang.URL+"/repo.git"
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := f.refused(ctx); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Errorf("err = %v", err)
	}
}

func TestFetchRemovesRefLock(t *testing.T) {
	f := newForge(t)
	f.remote.Branch = "a/b"
	f.plain(f.seed, "push", "--quiet", "../repo.git", "main:a/b")
	tip := f.output(f.seed, "rev-parse", "main")
	fetch := func() error {
		_, _, err := f.fetch(t.Context())
		return err
	}
	f.do(fetch())
	clone := filepath.Join(f.state, "clones", "sample.git")
	refs := filepath.Join(clone, "refs/pr-guard/target/a")
	outside := t.TempDir()
	exists := func(name string) bool {
		_, err := os.Lstat(name)
		return err == nil
	}
	stale, other, far := filepath.Join(refs, "b.lock"), filepath.Join(refs, "c.lock"), filepath.Join(outside, "b.lock")
	for _, name := range []string{stale, other, far} {
		f.do(os.WriteFile(name, nil, 0600))
	}
	f.do(fetch())
	if exists(stale) || !exists(other) {
		t.Error("the wrong lock was removed")
	}

	// A directory on the way that is a link.
	f.do(os.Rename(refs, refs+".real"))
	f.do(os.Symlink(outside, refs))
	if err := f.refused(t.Context()); !errors.Is(err, errClone) {
		t.Errorf("err = %v", err)
	}
	if !exists(far) {
		t.Error("removed through a link")
	}
	f.do(os.Remove(refs))
	f.do(os.Rename(refs+".real", refs))
	f.do(fetch())
	if got := f.output(clone, "rev-parse", "refs/pr-guard/target/a/b"); got != tip {
		t.Errorf("tip = %s", got)
	}
}

// A server that says nothing does not keep Git, and so the lock, for ever.
func TestFetchStalled(t *testing.T) {
	f := newForge(t)
	defer func(fetch, stall time.Duration) { fetchLimit, stallLimit = fetch, stall }(fetchLimit, stallLimit)
	fetchLimit, stallLimit = 30*time.Second, time.Second
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer hang.Close()
	defer close(release)
	f.remote.URL = hang.URL + "/repo.git"
	var exit *gitcmd.ExitError
	if err := f.refused(t.Context()); !errors.As(err, &exit) {
		t.Errorf("err = %v", err)
	}
}

// The test binary is the process that is killed in its first fetch. Its Git
// lives on and keeps the lock.
func TestKilledFirstClone(t *testing.T) {
	if url := os.Getenv("WORKSPACE_TEST_URL"); url != "" {
		f := newForge(t)
		f.remote.URL = url
		FetchTarget(t.Context(), f.git, os.Getenv("WORKSPACE_TEST_STATE"), f.remote)
		t.Fatal("the fetch ended")
	}
	f := newForge(t)
	asked, release := make(chan struct{}, 1), make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked <- struct{}{}
		<-release
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hang.Close()
	end := sync.OnceFunc(func() { close(release) }) // The Git of the killed process then ends.
	defer end()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestKilledFirstClone$")
	child.Env = append(os.Environ(), "WORKSPACE_TEST_URL="+hang.URL+"/repo.git", "WORKSPACE_TEST_STATE="+f.state,
		"TMPDIR="+t.TempDir()) // A killed test leaves its directory.
	f.do(child.Start())
	select {
	case <-asked:
	case <-time.After(30 * time.Second):
		t.Error("no request")
	}
	f.do(child.Process.Kill())
	child.Wait()

	left := func() []string {
		names, err := filepath.Glob(filepath.Join(f.state, "clones", "sample.[gn]*"))
		f.do(err)
		return names
	}
	if names := left(); len(names) != 1 || !strings.Contains(names[0], "sample.new-") {
		t.Fatalf("after the kill: %v", names)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := f.refused(ctx); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("while its Git runs: %v", err)
	}
	if names := left(); len(names) != 1 {
		t.Fatalf("while its Git runs: %v", names)
	}
	end()
	// A try that fails leaves nothing either.
	f.fail.Store(true)
	f.refused(t.Context())
	if names := left(); len(names) != 0 {
		t.Fatalf("after a failed try: %v", names)
	}
	f.fail.Store(false)
	f.want(f.output(f.seed, "rev-parse", "main"))
	if names := left(); len(names) != 1 || filepath.Base(names[0]) != "sample.git" {
		t.Errorf("after the next try: %v", names)
	}
}

func TestPruneClone(t *testing.T) {
	f := newForge(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	oldNow := pruneNow
	pruneNow = func() time.Time { return now }
	t.Cleanup(func() { pruneNow = oldNow })

	assertNoPrivate := func(err error) {
		t.Helper()
		for _, private := range []string{testToken, testHeader, "127.0.0.1", filepath.Dir(f.state)} {
			if strings.Contains(err.Error(), private) {
				t.Fatalf("error leaks private text: %v", err)
			}
		}
	}

	// Missing clones directory and missing clone are skipped without creating state.
	if ran, err := PruneClone(t.Context(), f.git, f.state, "sample", DefaultClonePruneInterval); err != nil || ran {
		t.Fatalf("missing clones dir: ran=%v err=%v", ran, err)
	}
	if _, err := os.Lstat(filepath.Join(f.state, "clones")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("clones dir was created: %v", err)
	}
	if ran, err := PruneClone(t.Context(), f.git, f.state, "../bad", DefaultClonePruneInterval); err == nil || ran {
		t.Fatalf("invalid alias: ran=%v err=%v", ran, err)
	} else {
		assertNoPrivate(err)
	}

	tip := f.output(f.seed, "rev-parse", "main")
	repo := f.want(tip)
	if ran, err := PruneClone(t.Context(), f.git, f.state, "absent", DefaultClonePruneInterval); err != nil || ran {
		t.Fatalf("missing clone: ran=%v err=%v", ran, err)
	}
	if _, err := os.Stat(f.log); err != nil {
		t.Fatal(err)
	}

	// Symlink clone is refused without running git.
	symState := filepath.Join(filepath.Dir(f.state), "sym-state")
	symClones := filepath.Join(symState, "clones")
	f.do(os.MkdirAll(symClones, 0o700))
	f.do(os.Symlink(repo.Dir, filepath.Join(symClones, "sample.git")))
	logBeforeSym, err := os.ReadFile(f.log)
	f.do(err)
	if ran, err := PruneClone(t.Context(), f.git, symState, "sample", DefaultClonePruneInterval); err == nil || ran {
		t.Fatalf("symlink clone: ran=%v err=%v", ran, err)
	} else {
		assertNoPrivate(err)
	}
	logAfterSym, err := os.ReadFile(f.log)
	f.do(err)
	if string(logAfterSym) != string(logBeforeSym) {
		t.Fatal("symlink clone ran git")
	}

	// Build linked worktree with detached HEAD, reflog-only commit, and staged-only blob.
	wt := filepath.Join(filepath.Dir(f.state), "wt")
	f.plain(repo.Dir, "worktree", "add", "--quiet", "--detach", wt, tip)
	f.do(os.WriteFile(filepath.Join(wt, "f"), []byte("v1\n"), 0o600))
	f.plain(wt, "add", "f")
	f.plain(wt, "commit", "--quiet", "-m", "c1")
	c1 := f.output(wt, "rev-parse", "HEAD")

	// Create application-level roots that Git's own reachability walk skips.
	mkUnref := func(msg string) string {
		f.do(os.WriteFile(filepath.Join(wt, "f"), []byte(msg+"\n"), 0o600))
		f.plain(wt, "add", "f")
		f.plain(wt, "commit", "--quiet", "-m", msg)
		c := f.output(wt, "rev-parse", "HEAD")
		f.plain(wt, "reset", "--quiet", "--hard", c1)
		return c
	}
	recAgent := mkUnref("record-agent")
	recOther := mkUnref("record-other")
	origHead := mkUnref("orig-head")
	bisectHead := mkUnref("bisect-head")
	wtRef := mkUnref("refs-worktree")
	bisectRef := mkUnref("refs-bisect")
	rewrittenRef := mkUnref("refs-rewritten")
	f.plain(wt, "reflog", "expire", "--expire=now", "--all")
	c2 := mkUnref("c2")
	f.plain(wt, "update-ref", "ORIG_HEAD", origHead)
	f.plain(wt, "update-ref", "BISECT_HEAD", bisectHead)
	f.plain(wt, "update-ref", "refs/worktree/saved", wtRef)
	f.plain(wt, "update-ref", "refs/bisect/good", bisectRef)
	f.plain(wt, "update-ref", "refs/rewritten/r1", rewrittenRef)

	f.do(os.WriteFile(filepath.Join(wt, "staged"), []byte("staged-only\n"), 0o600))
	f.plain(wt, "add", "staged")
	stagedBlob := f.output(wt, "rev-parse", ":staged")

	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	writeRec := func(handle, principal, refreshed string) {
		l, err := records.Lock(handle)
		f.do(err)
		defer l.Close()
		f.do(l.Write(recordVersion, record{
			Principal:  principal,
			Repository: "sample",
			Base:       tip,
			Created:    now,
			Refreshed:  refreshed,
		}))
	}
	writeRec("work-agent", "agent", recAgent)
	writeRec("work-other", "other", recOther)

	// Simulate an unreferenced merge-tree object in the bare clone.
	f.do(os.WriteFile(filepath.Join(f.seed, "f"), []byte("seed-conflict\n"), 0o600))
	f.plain(f.seed, "add", "f")
	f.plain(f.seed, "commit", "--quiet", "-m", "seed-conflict")
	otherTip := f.output(f.seed, "rev-parse", "HEAD")
	f.plain(repo.Dir, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", f.seed, otherTip)
	// merge-tree exits 1 on conflict and prints the unreferenced tree OID on stdout.
	mtCmd := f.command(repo.Dir, "merge-tree", "--write-tree", c1, otherTip)
	mtOut, _ := mtCmd.Output()
	mergeTree := strings.SplitN(strings.TrimSpace(string(mtOut)), "\n", 2)[0]
	if len(mergeTree) != 40 {
		t.Fatalf("expected merge-tree OID, got %q", string(mtOut))
	}

	// Add a packed unreferenced commit (fetched without ref and repacked).
	f.do(os.WriteFile(filepath.Join(f.seed, "f"), []byte("packed-unreferenced\n"), 0o600))
	f.plain(f.seed, "add", "f")
	f.plain(f.seed, "commit", "--quiet", "-m", "packed-unreferenced")
	packedUnref := f.output(f.seed, "rev-parse", "HEAD")
	f.plain(repo.Dir, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", f.seed, packedUnref)
	f.plain(repo.Dir, "repack", "-a", "-d", "-k", "-q")

	// Add a fresh unreferenced loose blob that must survive the 24h expiry.
	freshCmd := f.command(repo.Dir, "hash-object", "-w", "--stdin")
	freshCmd.Stdin = strings.NewReader("fresh-unreferenced\n")
	freshOut, err := freshCmd.Output()
	f.do(err)
	freshBlob := strings.TrimSpace(string(freshOut))

	// Backdate all objects except freshBlob by 48 hours.
	oldTime := time.Now().Add(-48 * time.Hour)
	f.do(filepath.WalkDir(filepath.Join(repo.Dir, "objects"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, freshBlob[2:]) {
			return err
		}
		return os.Chtimes(p, oldTime, oldTime)
	}))

	logBefore, err := os.ReadFile(f.log)
	f.do(err)
	ran, err := PruneClone(t.Context(), f.git, f.state, "sample", DefaultClonePruneInterval)
	if err != nil || !ran {
		t.Fatalf("PruneClone: ran=%v err=%v", ran, err)
	}
	logAfter, err := os.ReadFile(f.log)
	f.do(err)
	newLines := strings.TrimPrefix(string(logAfter), string(logBefore))
	var sawRepack, sawPrune bool
	for line := range strings.Lines(newLines) {
		for _, op := range []string{"update-ref ", "for-each-ref ", "cat-file ", "repack ", "prune "} {
			if strings.Contains(line, op) && !strings.HasSuffix(line, " keeps\n") {
				t.Errorf("%s ran without lock: %q", strings.TrimSpace(op), line)
			}
		}
		sawRepack = sawRepack || strings.Contains(line, "repack ")
		sawPrune = sawPrune || strings.Contains(line, "prune ")
	}
	if !sawRepack || !sawPrune {
		t.Fatalf("expected repack and prune in log, got %q", newLines)
	}
	if leftover := f.output(repo.Dir, "for-each-ref", pruneRefs); leftover != "" {
		t.Fatalf("temporary prune refs left behind: %q", leftover)
	}

	exists := func(oid string) bool {
		return f.command(repo.Dir, "cat-file", "-e", oid).Run() == nil
	}
	for label, oid := range map[string]string{
		"target tip":     tip,
		"worktree HEAD":  c1,
		"reflog commit":  c2,
		"staged blob":    stagedBlob,
		"fresh loose":    freshBlob,
		"record agent":   recAgent,
		"record other":   recOther,
		"ORIG_HEAD":      origHead,
		"BISECT_HEAD":    bisectHead,
		"refs/worktree":  wtRef,
		"refs/bisect":    bisectRef,
		"refs/rewritten": rewrittenRef,
	} {
		if !exists(oid) {
			t.Errorf("%s (%s) was pruned", label, oid)
		}
	}
	for label, oid := range map[string]string{
		"old merge-tree":   mergeTree,
		"old packed unref": packedUnref,
	} {
		if exists(oid) {
			t.Errorf("%s (%s) was not pruned", label, oid)
		}
	}

	// Fail closed on corrupt workspace record without running repack or prune.
	corruptRec := filepath.Join(f.state, recordKind, "corrupt.json")
	f.do(os.WriteFile(corruptRec, []byte("{not json"), 0o600))
	logBeforeFail, err := os.ReadFile(f.log)
	f.do(err)
	if ran, err := PruneClone(t.Context(), f.git, f.state, "sample", 0); err == nil || ran {
		t.Fatalf("corrupt record: ran=%v err=%v", ran, err)
	} else {
		assertNoPrivate(err)
	}
	logAfterFail, err := os.ReadFile(f.log)
	f.do(err)
	if diff := strings.TrimPrefix(string(logAfterFail), string(logBeforeFail)); strings.Contains(diff, "repack ") || strings.Contains(diff, "prune ") {
		t.Fatalf("corrupt record ran destructive git: %q", diff)
	}
	f.do(os.Remove(corruptRec))

	// Fail closed on invalid or symlinked ORIG_HEAD without running repack or prune.
	origPath := filepath.Join(repo.Dir, "worktrees", "wt", "ORIG_HEAD")
	origSaved, err := os.ReadFile(origPath)
	f.do(err)
	for name, tamper := range map[string]func(){
		"invalid": func() { f.do(os.WriteFile(origPath, []byte("not-a-commit\n"), 0o600)) },
		"symlink": func() {
			f.do(os.Remove(origPath))
			f.do(os.Symlink(filepath.Join(repo.Dir, "HEAD"), origPath))
		},
	} {
		tamper()
		logBeforeTamper, err := os.ReadFile(f.log)
		f.do(err)
		if ran, err := PruneClone(t.Context(), f.git, f.state, "sample", 0); err == nil || ran {
			t.Fatalf("%s ORIG_HEAD: ran=%v err=%v", name, ran, err)
		} else {
			assertNoPrivate(err)
		}
		logAfterTamper, err := os.ReadFile(f.log)
		f.do(err)
		if diff := strings.TrimPrefix(string(logAfterTamper), string(logBeforeTamper)); strings.Contains(diff, "repack ") || strings.Contains(diff, "prune ") {
			t.Fatalf("%s ORIG_HEAD ran destructive git: %q", name, diff)
		}
		f.do(os.Remove(origPath))
		f.do(os.WriteFile(origPath, origSaved, 0o600))
	}

	// Immediate second call respects minInterval and runs no git command.
	if ran, err := PruneClone(t.Context(), f.git, f.state, "sample", DefaultClonePruneInterval); err != nil || ran {
		t.Fatalf("second PruneClone: ran=%v err=%v", ran, err)
	}
	logAgain, err := os.ReadFile(f.log)
	f.do(err)
	if string(logAgain) != string(logAfter) {
		t.Fatalf("skipped PruneClone ran git: %q", strings.TrimPrefix(string(logAgain), string(logAfter)))
	}

	// Backwards clock jump triggers prune rather than starving GC.
	now = now.Add(-time.Hour)
	if ran, err := PruneClone(t.Context(), f.git, f.state, "sample", DefaultClonePruneInterval); err != nil || !ran {
		t.Fatalf("backwards clock PruneClone: ran=%v err=%v", ran, err)
	}

	// Advancing past minInterval triggers prune again.
	now = now.Add(25 * time.Hour)
	if ran, err := PruneClone(t.Context(), f.git, f.state, "sample", DefaultClonePruneInterval); err != nil || !ran {
		t.Fatalf("after interval PruneClone: ran=%v err=%v", ran, err)
	}

	// Busy lock returns store.ErrBusy.
	locks, err := store.Open(f.state, "clones")
	f.do(err)
	defer locks.Close()
	lock, err := locks.Lock("sample")
	f.do(err)
	defer lock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if ran, err := PruneClone(ctx, f.git, f.state, "sample", 0); !errors.Is(err, store.ErrBusy) || ran {
		t.Fatalf("busy lock: ran=%v err=%v", ran, err)
	} else {
		assertNoPrivate(err)
	}
}
