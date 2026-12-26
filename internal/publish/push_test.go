//go:build linux || darwin

package publish

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/sandbox"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

const pushToken = "synthetic-write-token-1234"

var pushHeader = base64.StdEncoding.EncodeToString([]byte("x-access-token:" + pushToken))

// pushFixture serves repo.git to requests with the token. The commits are made
// in seed, and clone.git is the private clone.
type pushFixture struct {
	t                         *testing.T
	root, seed, server, clone string
	log, out                  string
	d                         Delivery
	base                      string // The tip of main.
	pushes                    atomic.Int32
	// receive serves the request that sends the push. advertise runs before the
	// server lists its refs for a push.
	receive   http.HandlerFunc
	advertise func()
	backend   http.Handler
	handler   http.Handler // The server: the token, the counter and the backend.
	down      atomic.Bool
	// sync orders the writes of a test and of the server for the race detector,
	// which does not see that Git is between them.
	sync atomic.Bool
}

func newPush(t *testing.T) *pushFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &pushFixture{t: t, root: root, seed: filepath.Join(root, "seed"), server: filepath.Join(root, "repo.git"),
		clone: filepath.Join(root, "clone.git"), log: filepath.Join(root, "git.log"), out: filepath.Join(root, "out")}
	f.do(os.Mkdir(f.out, 0o700))
	f.git(root, "init", "--quiet", "--template=", "--initial-branch=main", f.seed)
	f.base = f.commit("a", "one\n")
	f.git(root, "clone", "--quiet", "--bare", "--template=", f.seed, f.server)
	f.git(f.server, "config", "http.receivepack", "true")
	f.git(root, "init", "--quiet", "--bare", "--template=", f.clone)
	f.fetch()
	bin, err := exec.LookPath("git")
	f.do(err)
	f.backend = &cgi.Handler{Path: bin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}
	f.receive = f.backend.ServeHTTP
	f.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.sync.Load()
		switch {
		case r.Header.Get("Authorization") != "Basic "+pushHeader || strings.Contains(r.URL.String(), pushToken):
			w.WriteHeader(http.StatusUnauthorized)
		case f.down.Load():
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
			f.pushes.Add(1)
			f.receive(w, r)
		default:
			if f.advertise != nil && r.URL.Query().Get("service") == "git-receive-pack" {
				f.advertise()
			}
			f.backend.ServeHTTP(w, r)
		}
	})
	server := httptest.NewServer(f.handler)
	t.Cleanup(server.Close)

	file := filepath.Join(root, "token")
	f.do(os.WriteFile(file, []byte(pushToken), 0o600))
	token, err := secret.Read(t.Context(), secret.Source{File: file})
	f.do(err)
	// This Git writes its arguments to the log, and says if it got the file 3. It
	// trusts the certificate of a test server.
	shim := filepath.Join(root, "git")
	f.do(os.WriteFile(shim, []byte("#!/bin/sh\nkept=; (: >&3) 2>/dev/null && kept=kept\nexport GIT_SSL_NO_VERIFY=1\necho $kept \"$@\" >>'"+
		f.log+"'\nexec '"+bin+"' \"$@\"\n"), 0o700))
	git, err := gitcmd.New(shim)
	f.do(err)
	f.d = Delivery{
		Hooks:    hook.Runner{Git: git, Repo: f.clone, Dir: filepath.Join(root, "checks")},
		Remote:   workspace.Remote{Alias: "sample", URL: server.URL + "/repo.git", Branch: "main", Token: token},
		Branch:   "topic",
		Expected: contract.TipAbsent,
		Target:   f.base,
		NoChecks: true,
	}
	return f
}

func (f *pushFixture) do(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// git runs plain Git. It does not stop the test, so a handler can use it.
func (f *pushFixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := sandbox.Git(context.WithoutCancel(f.t.Context()), dir, append([]string{"-c", "user.name=Ada",
		"-c", "user.email=ada@example.com"}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		f.t.Errorf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// commit writes a file in seed and returns the new commit.
func (f *pushFixture) commit(name, content string) string {
	f.t.Helper()
	f.do(os.WriteFile(filepath.Join(f.seed, name), []byte(content), 0o600))
	f.git(f.seed, "add", "--all")
	f.git(f.seed, "commit", "--quiet", "-m", name)
	return f.git(f.seed, "rev-parse", "HEAD")
}

// fetch copies everything of seed into the private clone.
func (f *pushFixture) fetch() {
	f.t.Helper()
	f.git(f.clone, "fetch", "--quiet", "--update-head-ok", f.seed, "+refs/*:refs/seed/*")
}

// publish puts a commit of seed on a branch of the server.
func (f *pushFixture) publish(id, branch string) {
	f.t.Helper()
	f.git(f.seed, "push", "--quiet", "--force", f.server, id+":refs/heads/"+branch)
}

// onServer is the commit of a branch of the server, or "".
func (f *pushFixture) onServer(branch string) string {
	f.t.Helper()
	return f.git(f.server, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch)
}

// check makes a shell script the only check. The directories are variables of
// the script.
func (f *pushFixture) check(script string) {
	script = "OUT='" + f.out + "'; SERVER='" + f.server + "'; " + script
	f.d.NoChecks = false
	f.d.Checks = []hook.Check{{Name: "scan", Stage: "check", Limit: time.Minute,
		Args: []string{"/bin/sh", "-c", script}}}
}

const passed = `echo '{"version":1,"result":"passed"}'`

// scan keeps the request and refuses a file with the word "secret".
const scan = `cat >"$OUT/request"; if grep -rq secret files; then
echo '{"version":1,"result":"refused","text":"a secret"}'; else ` + passed + `; fi`

// checked returns the commits that the last scan got, in their order.
func (f *pushFixture) checked() []string {
	f.t.Helper()
	request, err := os.ReadFile(filepath.Join(f.out, "request"))
	f.do(err)
	var ids []string
	for i, part := range strings.Split(string(request), `"file":"commits/`) {
		if i > 0 {
			ids = append(ids, part[:40])
		}
	}
	return ids
}

func (f *pushFixture) private(err error) {
	f.t.Helper()
	for _, private := range []string{pushToken, pushHeader, "127.0.0.1", f.root} {
		if err != nil && strings.Contains(err.Error(), private) {
			f.t.Fatalf("the error holds private text: %v", err)
		}
	}
}

// push runs Push and compares the tip and the error.
func (f *pushFixture) push(ctx context.Context, tip string, want error) {
	f.t.Helper()
	got, err := Push(ctx, f.d)
	if got != tip || !errors.Is(err, want) {
		f.t.Fatalf("got %q, %v, want %q, %v", got, err, tip, want)
	}
	f.private(err)
}

// nothing runs Push, which must fail before it sends anything.
func (f *pushFixture) nothing(ctx context.Context) error {
	f.t.Helper()
	before := f.git(f.server, "for-each-ref")
	tip, err := Push(ctx, f.d)
	if err == nil || tip != "" || errors.Is(err, ErrUnknown) {
		f.t.Fatalf("got %q, %v", tip, err)
	}
	if f.pushes.Load() != 0 || f.git(f.server, "for-each-ref") != before {
		f.t.Fatal("something was sent")
	}
	f.private(err)
	return err
}

func TestPush(t *testing.T) {
	f := newPush(t)
	lock, err := os.Create(filepath.Join(f.root, "lock"))
	f.do(err)
	defer lock.Close()
	f.d.Hooks.Keep = lock
	f.check(`env >"$OUT/env"; ` + scan)

	first := f.commit("b", "two\n")
	f.fetch()
	f.d.Commit = first
	f.push(t.Context(), first, nil) // A new branch.
	next := f.commit("c", "three\n")
	f.fetch()
	f.d.Commit, f.d.Expected = next, first
	f.push(t.Context(), next, nil) // A fast-forward.
	if got := f.checked(); !slices.Equal(got, []string{next}) {
		t.Errorf("the check got %v", got)
	}
	f.d.Expected = next
	f.push(t.Context(), next, nil) // Nothing to send.
	if f.onServer("topic") != next || f.pushes.Load() != 2 {
		t.Errorf("tip %s after %d pushes", f.onServer("topic"), f.pushes.Load())
	}

	// The token is in the header only.
	log, err := os.ReadFile(f.log)
	f.do(err)
	env, err := os.ReadFile(filepath.Join(f.out, "env"))
	f.do(err)
	for _, private := range []string{pushToken, pushHeader} {
		if strings.Contains(string(log)+string(env), private) {
			t.Error("the token is in the arguments of Git or reached the check")
		}
	}
	f.do(filepath.WalkDir(f.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || path == filepath.Join(f.root, "token") {
			return err
		}
		content, err := os.ReadFile(path)
		if strings.Contains(string(content), pushToken) || strings.Contains(string(content), pushHeader) {
			t.Error("the token is in", path)
		}
		return err
	}))
	// Only the push holds the lock file.
	for line := range strings.Lines(string(log)) {
		if strings.HasPrefix(line, "kept ") != strings.Contains(line, " push --quiet ") {
			t.Error("lock file:", line)
		}
	}
}

func TestPushHooksOfTheCloneDoNotRun(t *testing.T) {
	f := newPush(t)
	f.do(os.Mkdir(filepath.Join(f.clone, "hooks"), 0o700))
	f.do(os.WriteFile(filepath.Join(f.clone, "hooks", "pre-push"), []byte("#!/bin/sh\nexit 1\n"), 0o700))
	f.d.Commit = f.base
	f.push(t.Context(), f.base, nil)
}

// Commits of an earlier try are new. Those of the target branch are not.
func TestPushOnlyNewCommits(t *testing.T) {
	f := newPush(t)
	f.git(f.seed, "checkout", "--quiet", "-b", "work")
	left := f.commit("b", "two\n")
	amended := f.commit("c", "three\n")
	f.git(f.seed, "checkout", "--quiet", "main")
	main := f.commit("m", "main\n")
	f.publish(main, "main")
	f.git(f.seed, "checkout", "--quiet", "work")
	f.git(f.seed, "merge", "--quiet", "--no-edit", "main")
	merge := f.git(f.seed, "rev-parse", "HEAD")
	f.fetch()
	f.check(scan)
	f.d.Commit, f.d.Target = merge, main
	f.push(t.Context(), merge, nil)
	if got, want := f.checked(), []string{left, amended, merge}; !slices.Equal(got, want) {
		t.Errorf("commits %v, want %v", got, want)
	}
}

// A local ref can have the name of the commit. No check saw what it points at.
func TestPushTheCommitAndNotARefOfItsName(t *testing.T) {
	f := newPush(t)
	good := f.commit("b", "two\n")
	bad := f.commit("key", "secret\n")
	f.fetch()
	f.git(f.clone, "update-ref", "refs/heads/"+good, bad)
	f.git(f.clone, "update-ref", "refs/tags/"+good, bad)
	f.check(scan)
	f.d.Commit = good
	f.push(t.Context(), good, nil)
	if got := f.onServer("topic"); got != good {
		t.Errorf("pushed %s, want %s", got, good)
	}
}

// Over HTTP/2, libcurl sends the push again although it has "Connection: close".
func TestPushOnceToAServerWithHTTP2(t *testing.T) {
	f := newPush(t)
	server := httptest.NewUnstartedServer(f.handler)
	server.EnableHTTP2 = true
	type conn struct{}
	server.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, conn{}, c)
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	f.d.Remote.URL = server.URL + "/repo.git"
	// The connection closes without a reply, not only the stream.
	f.receive = func(_ http.ResponseWriter, r *http.Request) {
		r.Context().Value(conn{}).(*tls.Conn).NetConn().Close()
		panic(http.ErrAbortHandler)
	}
	f.d.Commit = f.commit("b", "two\n")
	f.fetch()
	f.push(t.Context(), contract.TipAbsent, ErrUnknown)
	if n := f.pushes.Load(); n != 1 {
		t.Errorf("%d requests sent the push", n)
	}
}

// The second of three commits adds a secret and the third removes it.
func TestPushChecksEveryCommit(t *testing.T) {
	f := newPush(t)
	f.commit("b", "two\n")
	f.commit("key", "secret\n")
	f.do(os.Remove(filepath.Join(f.seed, "key")))
	f.d.Commit = f.commit("c", "three\n")
	f.fetch()
	f.check(scan)
	var refusal workspace.Refusal
	if err := f.nothing(t.Context()); !errors.As(err, &refusal) || err.Error() != "check scan refused: a secret" {
		t.Errorf("err = %v", err)
	}
}

func TestPushRefused(t *testing.T) {
	f := newPush(t)
	old := f.commit("b", "two\n")
	other := f.commit("c", "three\n")
	f.git(f.seed, "reset", "--quiet", "--hard", old)
	next := f.commit("d", "four\n")
	f.git(f.seed, "tag", "-a", "-m", "v1", "v1", next)
	tag := f.git(f.seed, "rev-parse", "v1")
	f.fetch()
	f.publish(old, "topic")
	good := f.d
	good.Commit, good.Expected = next, old

	for name, test := range map[string]struct {
		change func(d *Delivery)
		want   error
	}{
		"moved tip":           {func(d *Delivery) { d.Expected = f.base }, ErrMoved},
		"nothing to send":     {func(d *Delivery) { d.Commit, d.Expected = f.base, f.base }, ErrMoved},
		"there, not absent":   {func(d *Delivery) { d.Expected = contract.TipAbsent }, ErrMoved},
		"gone":                {func(d *Delivery) { d.Branch = "new" }, ErrMoved},
		"not contained":       {func(d *Delivery) { d.Commit = f.base }, ErrNotContained},
		"a tag":               {func(d *Delivery) { d.Commit = tag }, errCommits},
		"a missing commit":    {func(d *Delivery) { d.Commit = strings.Repeat("1", 40) }, errCommits},
		"HEAD":                {func(d *Delivery) { d.Commit = "HEAD" }, errDelivery},
		"a deletion":          {func(d *Delivery) { d.Commit = "" }, errDelivery},
		"zero":                {func(d *Delivery) { d.Commit = zeroID }, errDelivery},
		"no expected tip":     {func(d *Delivery) { d.Expected = "" }, errDelivery},
		"no target tip":       {func(d *Delivery) { d.Target = "main" }, errDelivery},
		"a forced refspec":    {func(d *Delivery) { d.Commit = "+" + next }, errDelivery},
		"two refs":            {func(d *Delivery) { d.Branch = "topic:main" }, errDelivery},
		"a pattern":           {func(d *Delivery) { d.Branch = "top*" }, errDelivery},
		"no write token":      {func(d *Delivery) { d.Remote.Token = secret.Token{} }, errDelivery},
		"checks forgotten":    {func(d *Delivery) { d.NoChecks = false }, errDelivery},
		"checks contradicted": {func(d *Delivery) { d.Checks = []hook.Check{{}} }, errDelivery},
	} {
		t.Run(name, func(t *testing.T) {
			f.t, f.d = t, good
			test.change(&f.d)
			if err := f.nothing(t.Context()); !errors.Is(err, test.want) {
				t.Errorf("err = %v, want %v", err, test.want)
			}
		})
	}
	f.t = t

	// The branch is never the target branch, also when nothing else stops it.
	for _, branch := range []string{"main", "Main"} {
		f.d = good
		f.d.Branch, f.d.Commit, f.d.Expected = branch, other, f.base
		var refusal workspace.Refusal
		if err := f.nothing(t.Context()); !errors.As(err, &refusal) || !strings.Contains(err.Error(), "target branch") {
			t.Errorf("%s: %v", branch, err)
		}
	}

	f.d = good
	for name, script := range map[string]string{"fails": "exit 1", "no answer": "true"} {
		f.check(script)
		if err := f.nothing(t.Context()); !strings.HasPrefix(err.Error(), "check scan could not run") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The directory of the checks cannot be made. The cause names its path.
	f.check(passed)
	f.d.Hooks.Dir = filepath.Join(f.root, "token", "checks")
	f.nothing(t.Context())

	f.down.Store(true)
	f.d = good
	if err := f.nothing(t.Context()); !errors.Is(err, errRead) {
		t.Errorf("err = %v", err)
	}
}

func TestPushTipMovesWhileACheckRuns(t *testing.T) {
	f := newPush(t)
	f.d.Commit = f.commit("b", "two\n")
	f.fetch()
	f.publish(f.base, "topic")
	f.d.Expected = f.base
	// The branch goes, so a push would make it again.
	f.check(`git --git-dir="$SERVER" update-ref -d refs/heads/topic && ` + passed)
	f.push(t.Context(), "", ErrMoved)
	if f.pushes.Load() != 0 || f.onServer("topic") != "" {
		t.Error("something was sent")
	}
}

// ls-remote also lists a ref that only ends with the name of the branch.
func TestPushBesideARefWithTheSameEnd(t *testing.T) {
	f := newPush(t)
	f.publish(f.base, "a/refs/heads/topic")
	f.d.Commit = f.commit("b", "two\n")
	f.fetch()
	f.push(t.Context(), f.d.Commit, nil)
}

// Without the branch, Git would update such a ref instead of making the branch.
func TestPushBesideARefThatGitTakesForTheBranch(t *testing.T) {
	for _, ref := range []string{"refs/refs/heads/topic", "refs/tags/refs/heads/topic", "refs/heads/refs/heads/topic",
		"refs/remotes/refs/heads/topic", "refs/remotes/refs/heads/topic/HEAD"} {
		f := newPush(t)
		f.git(f.server, "update-ref", ref, f.base)
		f.d.Commit = f.commit("b", "two\n")
		f.fetch()
		if err := f.nothing(t.Context()); !errors.Is(err, ErrShadowed) {
			t.Errorf("%s: %v", ref, err)
		}
		// With the branch, Git cannot choose, or the other ref only looks alike.
		f.publish(f.base, "topic")
		f.d.Expected = f.base
		if err := f.nothing(t.Context()); !errors.Is(err, ErrShadowed) {
			t.Errorf("%s beside the branch: %v", ref, err)
		}
	}
}

func TestPushStoppedBefore(t *testing.T) {
	f := newPush(t)
	f.d.Commit = f.commit("b", "two\n")
	f.fetch()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := f.nothing(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	// Enough time for the checks, not for the push and the read.
	ctx, cancel = context.WithTimeout(t.Context(), pushLimit+readLimit-time.Second)
	defer cancel()
	if err := f.nothing(ctx); !errors.Is(err, ErrNoTime) {
		t.Errorf("err = %v", err)
	}
}

// A check and its children hold the lock, as the push does.
func TestPushGivesTheLockToChecks(t *testing.T) {
	f := newPush(t)
	lock, err := os.Create(filepath.Join(f.root, "lock"))
	f.do(err)
	defer lock.Close()
	f.d.Hooks.Keep = lock
	f.d.Commit = f.commit("b", "two\n")
	f.fetch()
	f.check(`(: >&3) 2>/dev/null && ` + passed)
	f.push(t.Context(), f.d.Commit, nil)
}

// abort serves the request and then closes the connection without the reply.
func (f *pushFixture) abort(after func()) http.HandlerFunc {
	return func(_ http.ResponseWriter, r *http.Request) {
		f.backend.ServeHTTP(httptest.NewRecorder(), r)
		after()
		f.sync.Store(true)
		panic(http.ErrAbortHandler)
	}
}

func TestPushResult(t *testing.T) {
	// newer is a commit above the pushed one, other is one beside it.
	var newer, other string
	pushed := func(f *pushFixture) string { return f.d.Commit }
	absent := func(*pushFixture) string { return contract.TipAbsent }
	for name, test := range map[string]struct {
		arrange func(f *pushFixture, cancel context.CancelFunc)
		tip     func(f *pushFixture) string
		want    error
		missing bool // The commit is not on the branch.
	}{
		"lost reply": {arrange: func(f *pushFixture, _ context.CancelFunc) { f.receive = f.abort(func() {}) }, tip: pushed},
		"below a newer commit": {arrange: func(f *pushFixture, _ context.CancelFunc) {
			f.receive = f.abort(func() {
				newer = f.git(f.server, "commit-tree", "-m", "newer", "-p", f.d.Commit, f.d.Commit+"^{tree}")
				f.git(f.server, "update-ref", "refs/heads/topic", newer)
			})
		}, tip: func(*pushFixture) string { return newer }},
		"replaced by another commit": {arrange: func(f *pushFixture, _ context.CancelFunc) {
			f.receive = f.abort(func() { f.git(f.server, "update-ref", "refs/heads/topic", other) })
		}, tip: func(*pushFixture) string { return other }, want: ErrUnknown, missing: true},
		"lost request": {arrange: func(f *pushFixture, _ context.CancelFunc) {
			f.receive = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
		}, tip: absent, want: ErrUnknown, missing: true},
		"a server hook refuses": {arrange: func(f *pushFixture, _ context.CancelFunc) {
			f.do(os.Mkdir(filepath.Join(f.server, "hooks"), 0o700))
			f.do(os.WriteFile(filepath.Join(f.server, "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0o700))
		}, tip: absent, want: ErrUnknown, missing: true},
		// The server would take a forced push here.
		"the branch moves during the push": {arrange: func(f *pushFixture, _ context.CancelFunc) {
			f.advertise = func() { f.git(f.server, "update-ref", "refs/heads/topic", other) }
		}, tip: func(*pushFixture) string { return other }, want: ErrUnknown, missing: true},
		"the read fails": {arrange: func(f *pushFixture, _ context.CancelFunc) {
			f.receive = f.abort(func() { f.down.Store(true) })
		}, tip: func(*pushFixture) string { return "" }, want: ErrUnknown},
		"stopped after the server took it": {arrange: func(f *pushFixture, cancel context.CancelFunc) {
			f.receive = f.abort(cancel)
		}, tip: pushed},
		"stopped before the server took it": {arrange: func(f *pushFixture, cancel context.CancelFunc) {
			f.receive = func(http.ResponseWriter, *http.Request) {
				cancel()
				panic(http.ErrAbortHandler)
			}
		}, tip: absent, want: ErrUnknown, missing: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPush(t)
			other = f.commit("o", "other\n")
			f.publish(other, "other")
			f.git(f.seed, "reset", "--quiet", "--hard", f.base)
			f.d.Commit = f.commit("b", "two\n")
			f.fetch()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			test.arrange(f, cancel)
			f.sync.Store(true)
			tip, err := Push(ctx, f.d)
			f.sync.Load()
			if want := test.tip(f); tip != want || !errors.Is(err, test.want) {
				t.Fatalf("got %q, %v, want %q, %v", tip, err, want, test.want)
			}
			f.private(err)
			if f.pushes.Load() > 1 {
				t.Error("pushed again")
			}
			if test.missing && f.onServer("topic") == f.d.Commit {
				t.Error("the commit is on the server")
			}
		})
	}
}
