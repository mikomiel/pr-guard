//go:build linux || darwin

package backend

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

const writeMarker = "synthetic-write-token"

type fakePull struct {
	title, body, branch, head string
	closed, merged, fork      bool
	base                      string // "" is main
}

// publishing is a workspace with one new file, on a server that is Git and a
// fake Forgejo in one.
type publishing struct {
	*fixture
	// mu is for a request that comes on a new connection after a lost reply.
	mu                sync.Mutex
	configuration     string
	handle, dir, base string
	pulls             []fakePull
	pushes            int
	// refusePush and refuseFetch fail each push and fetch. loseCreate drops the
	// reply after a create.
	refusePush, refuseFetch, loseCreate bool
	// denyPush is the status that the request for the refs of a push gets.
	denyPush int
	// unknownWriter answers 401 to every request with the write token.
	unknownWriter bool
	// blankCreate creates without the description. edit answers for a change of
	// a pull request if it is not nil, edits counts the others, and receive for a push. take is the server of Git.
	blankCreate bool
	edit        func(apply func(), w http.ResponseWriter)
	edits       int
	receive     func(take http.Handler, w http.ResponseWriter, r *http.Request)
	// more answers the API paths that a publication does not need. It reports
	// whether it did.
	more func(w http.ResponseWriter, r *http.Request, path string) bool
	// stopped leaves every request to Git without a reply, until the client goes away.
	stopped atomic.Bool
	// hideBranch fails each read of the branch of the workspace, and only that.
	// requests counts what reaches the server.
	hideBranch, hangFetch atomic.Bool
	requests              atomic.Int64
	hung                  atomic.Int64 // Requests that got no answer.
	refuseList            bool         // Of the pull requests.
}

func newPublishing(t *testing.T) *publishing {
	t.Helper()
	f := initPublishing(t, newFixture(t))
	t.Cleanup(func() { publishStep = func(string) {} })
	return f
}

func newParallelPublishing(t *testing.T) *publishing {
	t.Helper()
	return initPublishing(t, newParallelFixture(t))
}

func initPublishing(t *testing.T, base *fixture) *publishing {
	t.Helper()
	f := &publishing{fixture: base}
	f.git("-C", "owner/name.git", "config", "http.receivepack", "true")
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: bin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + f.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			f.api(w, r)
			return
		}
		if f.stopped.Load() {
			f.hung.Add(1)
			hang(r)
		}
		if f.refuseFetch && strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			raw, _ := io.ReadAll(r.Body) // ls-remote sends no "command=fetch".
			if bytes.Contains(raw, []byte("command=fetch")) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		if f.hangFetch.Load() && strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			raw, _ := io.ReadAll(r.Body)
			if bytes.Contains(raw, []byte("command=fetch")) {
				f.hung.Add(1)
				hang(r)
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		if f.hideBranch.Load() && strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			raw, _ := io.ReadAll(r.Body)
			// Only ls-remote asks for all refs.
			if bytes.Contains(raw, []byte("command=ls-refs")) && !bytes.Contains(raw, []byte("ref-prefix")) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		if _, token, _ := r.BasicAuth(); f.unknownWriter && token == writeMarker {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.denyPush != 0 && r.URL.Query().Get("service") == "git-receive-pack" {
			w.WriteHeader(f.denyPush)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			if f.refusePush {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			f.pushes++
			if f.receive != nil {
				f.receive(backend, w, r)
				return
			}
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	f.url = server.URL

	scan := f.script("scan", `if grep -rq secret commits files; then echo '{"version":1,"result":"refused","text":"x"}'
else echo '{"version":1,"result":"passed"}'; fi`)
	rule := f.script("rule", `if grep -rq forbidden files; then echo '{"version":1,"result":"refused","text":"a rule"}'
elif grep -rq broken files; then exit 7; else echo '{"version":1,"result":"passed"}'; fi`)
	write := filepath.Join(f.root, "write-token")
	f.put(write, writeMarker+"\n")
	f.configuration = "version = 1\nstate_dir = \"" + f.state + "\"\nworkspace_dir = \"" + filepath.Join(f.root, "work") +
		"\"\nprincipal = \"agent\"\n[forge]\nkind = \"forgejo\"\nurl = \"" + f.url + "\"\ntoken = %TOKEN%\n" +
		"write_token = { file = \"" + write + "\" }\n" +
		"[[checks]]\nname = \"scan\"\ncommand = [\"" + scan + "\"]\n[[checks]]\nname = \"rule\"\ncommand = [\"" + rule + "\"]\n" +
		"[[repositories]]\nalias = \"sample\"\nrepository = \"owner/name\"\nchecks = [\"scan\", \"rule\"]\nsecret_scan = \"scan\"\n"
	f.handle, _ = f.prepare(f.loaded(), "one")
	f.dir = filepath.Join(f.root, "work", f.handle)
	f.base = f.out("-C", "seed", "rev-parse", "HEAD")
	f.put(filepath.Join(f.dir, "a.txt"), "content\n")
	return f
}

func (f *publishing) loaded() *config.Config {
	f.t.Helper()
	cfg, _ := load(f.t, f.configuration)
	return cfg
}

func (f *publishing) script(name, body string) string {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	f.put(path, "#!/bin/sh\n"+body+"\n")
	if err := os.Chmod(path, 0o700); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *publishing) put(path, content string) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *publishing) out(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.root
	out, err := cmd.Output()
	if err != nil {
		f.t.Error(args, err)
	}
	return strings.TrimSpace(string(out))
}

func (f *publishing) remote() string {
	f.t.Helper()
	return f.out("-C", "owner/name.git", "for-each-ref", "--format=%(objectname)", "refs/heads/"+f.handle)
}

func (f *publishing) entry(i int) map[string]any {
	p := f.pulls[i]
	repo := map[string]any{"full_name": "owner/name"}
	state, head := "open", f.out("-C", "owner/name.git", "for-each-ref", "--format=%(objectname)", "refs/heads/"+p.branch)
	if p.closed {
		state = "closed"
	}
	ref, from, base := p.branch, repo, p.base
	if base == "" {
		base = "main"
	}
	if head == "" { // As Forgejo answers for a deleted branch.
		head, ref = p.head, "refs/pull/"+strconv.Itoa(i+1)+"/head"
	} else if p.closed && p.head != "" { // A closed pull request keeps its commit.
		head = p.head
	}
	if p.fork {
		from = map[string]any{"full_name": "other/name"}
	}
	return map[string]any{"number": i + 1, "state": state, "merged": p.merged, "draft": false, "title": p.title, "body": p.body,
		"head": map[string]any{"label": p.branch, "ref": ref, "sha": head, "repo": from},
		"base": map[string]any{"ref": base, "repo": repo}}
}

func (f *publishing) api(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	token := "token " + marker
	if r.Method != http.MethodGet {
		token = "token " + writeMarker
	}
	path, found := strings.CutPrefix(r.URL.Path, "/api/v1/repos/owner/name/")
	var answer any
	switch {
	case r.Header.Get("Authorization") != token || !found:
		w.WriteHeader(http.StatusUnauthorized)
		return
	case f.more != nil && f.more(w, r, path):
		return
	case r.Method == http.MethodPost && path == "pulls":
		var in map[string]string
		raw, _ := io.ReadAll(r.Body)
		if json.Unmarshal(raw, &in) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if f.blankCreate {
			in["body"] = ""
		}
		f.pulls = append(f.pulls, fakePull{title: in["title"], body: in["body"], branch: in["head"], head: f.remote()})
		if f.loseCreate {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusCreated)
		answer = f.entry(len(f.pulls) - 1)
	case r.Method == http.MethodPatch:
		n, _ := strconv.Atoi(strings.TrimPrefix(path, "pulls/"))
		var in map[string]string
		if json.NewDecoder(r.Body).Decode(&in) != nil || n < 1 || n > len(f.pulls) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		apply := func() {
			if title := in["title"]; title != "" { // Forgejo ignores an empty one.
				f.pulls[n-1].title = title
			}
			f.pulls[n-1].body = in["body"]
		}
		if f.edit != nil {
			f.edit(apply, w)
			return
		}
		f.edits++
		apply()
		w.WriteHeader(http.StatusCreated)
		answer = f.entry(n - 1)
	case path == "pulls" && f.refuseList:
		w.WriteHeader(http.StatusInternalServerError)
		return
	case path == "pulls":
		list := []any{}
		for i := range f.pulls {
			if r.URL.Query().Get("page") == "1" {
				list = append(list, f.entry(i))
			}
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(len(f.pulls)))
		answer = list
	case strings.HasPrefix(path, "git/refs/pull/"):
		n, _ := strconv.Atoi(strings.Split(path, "/")[3])
		answer = []any{map[string]any{"ref": "refs/" + strings.TrimPrefix(path, "git/refs/"),
			"object": map[string]any{"sha": f.pulls[n-1].head}}}
	default:
		n, err := strconv.Atoi(strings.TrimPrefix(path, "pulls/"))
		if err != nil || n < 1 || n > len(f.pulls) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		answer = f.entry(n - 1)
	}
	json.NewEncoder(w).Encode(answer)
}

// snapshot is that of the workspace for any tip.
func (f *publishing) snapshot(tip string) string {
	f.t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		f.t.Fatal(err)
	}
	git, err := gitcmd.New(bin)
	if err != nil {
		f.t.Fatal(err)
	}
	view, err := workspace.Look(f.state, filepath.Join(f.root, "work"), "agent", f.handle)
	if err != nil {
		f.t.Fatal(err)
	}
	state, err := view.State(f.t.Context(), git, tip)
	if err != nil {
		f.t.Fatal(err)
	}
	return state.Snapshot
}

// request is a publication of what preview shows.
func (f *publishing) request() contract.PublishRequest {
	f.t.Helper()
	argument := `{"handle":"` + f.handle + `"}`
	got := f.call(f.loaded(), "one", "preview", argument)
	r, ok := checked(f.t, got, argument).Data.(contract.Report)
	if !ok {
		f.t.Fatal("no report:", got)
	}
	return contract.PublishRequest{Handle: f.handle, Base: r.Base, ExpectedTip: r.Tip, Snapshot: r.Snapshot,
		Paths: []string{"a.txt"}, Title: "Add a file", Body: "Because."}
}

// finishing is r without paths, title and body.
func finishing(r contract.PublishRequest) contract.PublishRequest {
	r.Paths, r.Title, r.Body = []string{}, "", ""
	return r
}

func (f *publishing) publish(session string, r contract.PublishRequest) string {
	f.t.Helper()
	raw, err := jsonv2.Marshal(r)
	if err != nil {
		f.t.Fatal(err)
	}
	got := f.call(f.loaded(), session, "publish", string(raw))
	if strings.Contains(got, writeMarker) || strings.Contains(got, f.root) {
		f.t.Error("the reply shows too much:", got)
	}
	return got
}

func (f *publishing) commits() string {
	f.t.Helper()
	return f.out("-C", f.dir, "rev-list", "--count", f.base+"..HEAD")
}

func (f *publishing) lanes() string {
	f.t.Helper()
	return f.call(f.loaded(), "one", "lanes", `{}`)
}

// published expects one commit, on the server too, and one pull request.
func (f *publishing) published(got string) {
	f.t.Helper()
	head := f.out("-C", f.dir, "rev-parse", "HEAD")
	want(f.t, got, `"outcome":"ok"`, `"commit":"`+head+`"`, `"remote_tip":"`+head+`"`,
		`"repository":"sample"`, `"pull_request":1`)
	if f.commits() != "1" || f.remote() != head || len(f.pulls) != 1 || f.pushes != 1 {
		f.t.Error(f.commits(), f.remote(), len(f.pulls), f.pushes)
	}
	want(f.t, f.lanes(), `"unresolved":false`, `"pull_request":1,"head":"`+head+`"`)
}

// nothing expects that the publication had no effect.
func (f *publishing) nothing(got string, parts ...string) {
	f.t.Helper()
	want(f.t, got, parts...)
	content, err := os.ReadFile(filepath.Join(f.dir, "a.txt"))
	if f.commits() != "0" || f.remote() != "" || f.pushes != 0 || err != nil || len(content) == 0 {
		f.t.Error("an effect:", got, f.commits(), f.remote(), f.pushes)
	}
	want(f.t, f.lanes(), `"unresolved":false`)
}

func TestPublish(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.published(f.publish("one", r))
	if parent, main := f.out("-C", f.dir, "rev-parse", "HEAD^"), f.out("-C", "owner/name.git", "rev-parse", "main"); parent != f.base || main != f.base {
		t.Error("the parent or the target branch:", parent, main)
	}
	if got := f.out("-C", f.dir, "log", "-1", "--format=%an <%ae>|%cn|%B"); got !=
		"agent <agent@pr-guard.invalid>|agent|Add a file\n\nBecause." {
		t.Errorf("%q", got)
	}
	if p := f.pulls[0]; p.title != "Add a file" || p.body != "Because." {
		t.Error(p)
	}
	// A repeat writes nothing, so it needs no write token, and renews the lease.
	if err := os.Remove(filepath.Join(f.root, "write-token")); err != nil {
		t.Fatal(err)
	}
	f.setLease(f.handle, -1)
	f.published(f.publish("one", r))
	want(t, f.call(f.loaded(), "two", "claim", `{"handle":"`+f.handle+`"}`), `"held"`)
	f.published(f.publish("one", finishing(r)))
	f.put(filepath.Join(f.root, "write-token"), writeMarker+"\n")
	changed := r
	changed.Title = "Another"
	want(t, f.publish("one", changed), `"stale_revision","field":"snapshot"`)

	// A second commit on top keeps the pull request.
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	second := f.request()
	second.Title = "Change the file"
	want(t, f.publish("one", second), `"outcome":"ok"`, `"pull_request":1`)
	if f.commits() != "2" || len(f.pulls) != 1 || f.pulls[0].title != "Add a file" {
		t.Error(f.commits(), f.pulls)
	}
	want(t, f.lanes(), `"head":"`+f.remote()+`"`)
}

func TestPublishRefused(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	change := func(edit func(*contract.PublishRequest)) contract.PublishRequest {
		next := r
		edit(&next)
		return next
	}
	other := strings.Repeat("1", 40)
	type c struct {
		request contract.PublishRequest
		reply   string
	}
	for _, c := range []c{
		{change(func(r *contract.PublishRequest) { r.Snapshot = strings.Repeat("1", 64) }), `"stale_revision","field":"snapshot"`},
		{change(func(r *contract.PublishRequest) { r.Base = other }), `"stale_revision","field":"base"`},
		{change(func(r *contract.PublishRequest) { r.Title = "" }), `"requirements_not_met","problems":[{"field":"title"`},
		{change(func(r *contract.PublishRequest) { r.Title = strings.Repeat("ż", 128) }), `"requirements_not_met","problems":[{"field":"title"`},
		{change(func(r *contract.PublishRequest) { r.Inputs = map[string]any{"risk": "low"} }), `"invalid_value","field":"inputs"`},
		{change(func(r *contract.PublishRequest) { r.Paths = []string{"b.txt"} }), `"requirements_not_met"`},
		{change(func(r *contract.PublishRequest) { r.Title = "secret" }), "refused title"},
		{finishing(r), "no record"},
		// The snapshot holds the tip, so another tip needs its own.
		{change(func(r *contract.PublishRequest) { r.ExpectedTip, r.Snapshot = other, f.snapshot(other) }),
			`"stale_revision","field":"expected_tip"`},
	} {
		f.nothing(f.publish("one", c.request), c.reply)
	}

	f.nothing(f.publish("two", r), `"not_holder"`)
	f.nothing(f.publish("", r), `"backend_unavailable"`)
	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	lock := mustLock(t, records, f.handle)
	if got := f.publish("one", r); got != busy {
		t.Error(got)
	}
	lock.Close()
	// Also with no current lease, only a claim makes another the holder.
	f.setLease(f.handle, -1)
	f.nothing(f.publish("two", r), `"not_holder"`)

	good := f.configuration
	for _, c := range [][3]string{
		{"write_token = ", "# ", `"backend_unavailable"`},
		{"secret_scan = \"scan\"", "", "has no secret_scan"},
	} {
		f.configuration = strings.Replace(good, c[0], c[1], 1)
		f.log.Reset()
		f.nothing(f.publish("one", r), c[2])
		if f.log.Len() == 0 {
			t.Error("the operator is told nothing")
		}
	}
	f.configuration = good

	// The checks refuse, or cannot run, before HEAD moves.
	for content, reply := range map[string]string{
		"secret\n":    "the secret scan, refused a new commit",
		"forbidden\n": "check rule refused: a rule",
		"broken\n":    `"backend_unavailable","problems":[{"message":"check rule could not run`,
	} {
		f.put(filepath.Join(f.dir, "a.txt"), content)
		f.nothing(f.publish("one", f.request()), reply)
	}

	// Without a record, empty paths do not confirm an open pull request either.
	f.put(filepath.Join(f.dir, "a.txt"), "content\n")
	f.pulls = []fakePull{{branch: f.handle, head: other}}
	f.nothing(f.publish("one", finishing(f.request())), `"requirements_not_met"`, "no record")

	f.pulls = []fakePull{{branch: f.handle, head: other}, {branch: f.handle, head: other}}
	f.nothing(f.publish("one", f.request()), `"ambiguous_match","field":"handle"`)
}

// stop publishes and ends the process behind one step, as a kill does.
func (f *publishing) stop(at string, r contract.PublishRequest) {
	f.t.Helper()
	f.interrupt(at, func() { f.publish("one", r) })
}

// interrupt ends act behind one step.
func (f *publishing) interrupt(at string, act func()) {
	f.t.Helper()
	stop := func(name string) {
		if name == at {
			panic(at)
		}
	}
	if f.hooks.diagnostics != nil {
		prev := f.hooks.publishStep
		f.hooks.publishStep = stop
		defer func() {
			f.hooks.publishStep = prev
			if recover() != at {
				f.t.Fatal("did not stop at", at)
			}
		}()
		act()
		return
	}
	publishStep = stop
	defer func() {
		publishStep = func(string) {}
		if recover() != at {
			f.t.Fatal("did not stop at", at)
		}
	}()
	act()
}

func TestPublishStopped(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"committed", "pushed", "opened"} {
		for _, empty := range []bool{false, true} {
			t.Run(at+strconv.FormatBool(empty), func(t *testing.T) {
				t.Parallel()
				f := newParallelPublishing(t)
				r := f.request()
				f.stop(at, r)
				session := "one"
				if empty {
					session = "two"
					f.setLease(f.handle, -1)
					want(t, f.call(f.loaded(), session, "claim", `{"handle":"`+f.handle+`"}`), `"taken_over":true`)
					r = finishing(f.request())
				}
				got := f.publish(session, r)
				head := f.out("-C", f.dir, "rev-parse", "HEAD")
				want(t, got, `"outcome":"ok"`, `"remote_tip":"`+head+`"`, `"pull_request":1`)
				if f.commits() != "1" || f.remote() != head || len(f.pulls) != 1 || f.pushes != 1 {
					t.Error(f.commits(), f.remote(), len(f.pulls), f.pushes)
				}
				want(t, f.lanes(), `"unresolved":false`)
				if p := f.pulls[0]; p.title != "Add a file" || p.body != "Because." {
					t.Error(p)
				}
			})
		}
	}
}

func TestPublishOutOfTimeAfterCommit(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.hooks.afterCommit = func(ctx context.Context) context.Context {
		ctx, cancel := context.WithTimeout(ctx, config.PushLimit)
		t.Cleanup(cancel)
		return ctx
	}
	r := f.request()
	want(t, f.publish("one", r), `"reason":"backend_unavailable"`, "not enough time", ": the commit used it",
		"Publish it with empty paths")
	want(t, f.lanes(), `"unresolved":true`)
	if f.commits() != "1" || f.pushes != 0 {
		t.Error(f.commits(), f.pushes)
	}
	// The way that the answer names works.
	f.hooks.afterCommit = nil
	f.published(f.publish("one", finishing(r)))
	if f.commits() != "1" || f.pushes != 1 {
		t.Error(f.commits(), f.pushes)
	}
}

func TestPublishLostPush(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.refusePush = true
	got := f.publish("one", r)
	head := f.out("-C", f.dir, "rev-parse", "HEAD")
	want(t, got, `"outcome":"uncertain"`, `"commit":"`+head+`"`)
	if strings.Contains(got, `"remote_tip"`) || len(f.pulls) != 0 {
		t.Error(got)
	}
	want(t, f.lanes(), `"unresolved":true`, `"path":"`+f.dir+`"`)
	// A refused request does not renew the lease.
	f.setLease(f.handle, -1)
	// Nothing new on top of it, and no changed request with the old snapshot.
	changed := r
	changed.Title = "Another"
	want(t, f.publish("one", changed), `"stale_revision","field":"snapshot"`)
	f.put(filepath.Join(f.dir, "b.txt"), "b\n")
	next := changed
	next.Paths, next.Snapshot = []string{"b.txt"}, f.snapshot(contract.TipAbsent)
	want(t, f.publish("one", next), "Publish it first")
	want(t, f.publish("one", r), `"stale_revision","field":"snapshot"`)
	want(t, f.call(f.loaded(), "two", "lanes", `{}`), `"holder":"none"`)
	if err := os.Remove(filepath.Join(f.dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	f.refusePush = false
	f.published(f.publish("one", finishing(r)))
}

func TestPublishLostCreate(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.loseCreate = true
	r := f.request()
	f.published(f.publish("one", r)) // A read finds it.
	f.published(f.publish("one", r))
}

func TestPublishBranchMovedAfterCommit(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.hooks.publishStep = func(name string) {
		if name == "committed" {
			f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle, f.base)
		}
	}
	want(t, f.publish("one", r), `"outcome":"uncertain"`, `"commit":"`)
	if f.pushes != 0 || len(f.pulls) != 0 {
		t.Error(f.pushes, f.pulls)
	}
}

func TestPublishEnded(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.stop("pushed", r)
	f.pulls = []fakePull{{branch: f.handle, head: f.remote(), closed: true}}
	want(t, f.publish("one", finishing(r)), `"pull_request_closed","field":"handle"`)
	f.pulls = nil
	f.git("-C", "owner/name.git", "update-ref", "-d", "refs/heads/"+f.handle)
	// A closed record is never pushed again.
	want(t, f.publish("one", finishing(r)), "no longer has the commit")
	if f.remote() != "" || f.pushes != 1 || len(f.pulls) != 0 {
		t.Error(f.remote(), f.pushes, f.pulls)
	}
}

// The commit that finish pushes passes the checks again.
func TestPublishFinishChecks(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.stop("committed", r)
	f.script("rule", `echo '{"version":1,"result":"refused","text":"a new rule"}'`)
	// Empty paths get this answer again, so it names the way out.
	advice := "git reset --soft " + f.base
	want(t, f.publish("one", finishing(r)), "check rule refused: a new rule", advice)
	f.put(filepath.Join(f.dir, "a.txt"), "fixed\n")
	want(t, f.publish("one", f.request()), "Publish it first", advice)
	if f.remote() != "" || f.pushes != 0 || len(f.pulls) != 0 {
		t.Error(f.remote(), f.pushes, f.pulls)
	}
	f.script("rule", `echo '{"version":1,"result":"passed"}'`)
	f.out("-C", f.dir, "reset", "-q", "--soft", f.base)
	f.published(f.publish("one", f.request()))
}

// The texts of the record are scanned again before the pull request.
func TestPublishFinishTexts(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.stop("committed", r)
	f.script("scan", `if grep -rq Because .; then echo '{"version":1,"result":"refused","text":"x"}'
else echo '{"version":1,"result":"passed"}'; fi`)
	want(t, f.publish("one", finishing(r)), "refused title, body")
	if f.pushes != 0 || len(f.pulls) != 0 {
		t.Error(f.pushes, f.pulls)
	}
}

func TestPublishFinishAmbiguous(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.stop("pushed", r)
	pull := fakePull{branch: f.handle, head: f.remote()}
	f.pulls = []fakePull{pull, pull}
	want(t, f.publish("one", finishing(r)), `"ambiguous_match","field":"handle"`)
}

// The pull requests decide also before a recorded commit is pushed.
func TestPublishFinishPulls(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.stop("committed", r)
	head := f.out("-C", f.dir, "rev-parse", "HEAD")
	open := fakePull{branch: f.handle, head: head}
	f.pulls = []fakePull{open, open}
	want(t, f.publish("one", finishing(r)), `"ambiguous_match","field":"handle"`)
	f.pulls = []fakePull{{branch: f.handle, head: head, closed: true}}
	want(t, f.publish("one", finishing(r)), `"pull_request_closed","field":"handle"`)
	want(t, f.lanes(), `"unresolved":false`)
	if f.pushes != 0 || f.remote() != "" {
		t.Error(f.pushes, f.remote())
	}
}

// A new change needs the tip that is on the remote branch, also after a push.
func TestPublishOldTip(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.stop("pushed", r)
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	r.Snapshot = f.snapshot(r.ExpectedTip)
	want(t, f.publish("one", r), `"stale_revision","field":"expected_tip"`)
}

// Only the recorded commit can be below a new one, or be finished.
func TestPublishOwnCommit(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.published(f.publish("one", r))
	// A clean workspace at another commit is not what was published.
	f.out("-C", f.dir, "reset", "-q", "--hard", f.base)
	want(t, f.publish("one", finishing(r)), `"stale_revision","field":"snapshot"`)
	f.out("-C", f.dir, "reset", "-q", "--hard", f.remote())
	f.out("-C", f.dir, "-c", "user.name=a", "-c", "user.email=a@example.com",
		"commit", "-q", "--allow-empty", "-m", "own")
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	next := r
	next.ExpectedTip = f.remote()
	next.Snapshot = f.snapshot(next.ExpectedTip)
	want(t, f.publish("one", next), `"requirements_not_met"`)
	want(t, f.publish("one", finishing(next)), "is not the recorded one")
	if f.pushes != 1 {
		t.Error(f.pushes)
	}
}

// A commit that HEAD never named leaves no record.
func TestPublishHeadNotMoved(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	lock := f.out("-C", f.dir, "rev-parse", "--path-format=absolute", "--git-path", "HEAD")
	f.put(lock+".lock", "")
	got := f.publish("one", r)
	if strings.Contains(got, `"outcome":"ok"`) || strings.Contains(got, `"uncertain"`) {
		t.Error(got)
	}
	f.nothing(got)
	if err := os.Remove(lock + ".lock"); err != nil {
		t.Fatal(err)
	}
	f.published(f.publish("one", r))
}

// A branch with more than the commit is not the publication.
func TestPublishBranchBeyondCommit(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.stop("pushed", r)
	commit := f.remote()
	f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle,
		f.out("-C", "owner/name.git", "-c", "user.name=a", "-c", "user.email=a@example.com",
			"commit-tree", "-p", commit, "-m", "more", commit+"^{tree}"))
	// The commit is there, so the result is the tip, also when it is found again.
	tip := f.remote()
	for range 2 {
		want(t, f.publish("one", finishing(r)), `"outcome":"ok"`, `"commit":"`+tip+`"`,
			`"remote_tip":"`+tip+`"`, `"pull_request":1`)
	}
}

// A call that has just pushed is not ok with another tip.
func TestPublishOvertaken(t *testing.T) {
	t.Parallel()
	for _, finish := range []bool{false, true} {
		t.Run(strconv.FormatBool(finish), func(t *testing.T) {
			t.Parallel()
			overtaken(t, finish)
		})
	}
}

func overtaken(t *testing.T, finish bool) {
	f := newParallelPublishing(t)
	r := f.request()
	if finish {
		f.stop("committed", r)
		r = finishing(r)
	}
	hook := filepath.Join(f.root, "owner/name.git/hooks/post-receive")
	f.put(hook, `#!/bin/sh
read old new ref
git update-ref "$ref" "$(git -c user.name=a -c user.email=a@example.com commit-tree -p "$new" -m more "$new^{tree}")"
`)
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	got := f.publish("one", r)
	want(t, got, `"outcome":"uncertain"`, `"commit":"`+f.out("-C", f.dir, "rev-parse", "HEAD")+`"`,
		`"remote_tip":"`+f.remote()+`"`)
}

// A closed or merged pull request of the first commit also stops publishing
// a second commit that was recorded while it was open.
func TestPublishAfterClosedPull(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		end    func(f *publishing, c1 string)
		replay func(f *publishing, r contract.PublishRequest) contract.PublishRequest
	}{
		"closed same request": {
			end:    func(f *publishing, c1 string) { f.pulls[0].head, f.pulls[0].closed = c1, true },
			replay: func(_ *publishing, r contract.PublishRequest) contract.PublishRequest { return r },
		},
		"closed empty paths": {
			end:    func(f *publishing, c1 string) { f.pulls[0].head, f.pulls[0].closed = c1, true },
			replay: func(_ *publishing, r contract.PublishRequest) contract.PublishRequest { return finishing(r) },
		},
		"squash-merged and deleted": {
			end: func(f *publishing, c1 string) {
				f.pulls[0].head, f.pulls[0].closed, f.pulls[0].merged = c1, true, true
				f.git("-C", "owner/name.git", "update-ref", "-d", "refs/heads/"+f.handle)
			},
			replay: func(f *publishing, r contract.PublishRequest) contract.PublishRequest {
				next := finishing(r)
				next.ExpectedTip, next.Snapshot = contract.TipAbsent, f.snapshot(contract.TipAbsent)
				return next
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newParallelPublishing(t)
			f.published(f.publish("one", f.request()))
			c1 := f.remote()
			f.put(filepath.Join(f.dir, "a.txt"), "more\n")
			r := f.request()
			f.refusePush = true
			want(t, f.publish("one", r), `"outcome":"uncertain"`)
			c2 := f.out("-C", f.dir, "rev-parse", "HEAD")
			test.end(f, c1)
			tip := f.remote()
			f.refusePush = false
			got := f.publish("one", test.replay(f, r))
			want(t, got, `"pull_request_closed","field":"handle"`, "Nothing was published", "Prepare a new workspace")
			if f.remote() != tip || f.pushes != 1 || len(f.pulls) != 1 || f.out("-C", f.dir, "rev-parse", "HEAD") != c2 {
				t.Error("an effect:", f.remote(), f.pushes, len(f.pulls))
			}
			// The unpushed commit stays unfinished until discarded (or reset).
			want(t, f.lanes(), `"unresolved":true`)
			want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`)
		})
	}
}

// A pull request closing after publishNew checks pulls and before OpenPull
// does not open a duplicate pull request.
func TestPublishClosedMidPublishNew(t *testing.T) {
	t.Parallel()
	t.Run("closed before openPull", func(t *testing.T) {
		t.Parallel()
		f := newParallelPublishing(t)
		f.published(f.publish("one", f.request()))
		c1 := f.remote()
		f.put(filepath.Join(f.dir, "a.txt"), "more\n")
		r := f.request()
		f.hooks.publishStep = func(name string) {
			if name == "pushed" {
				f.pulls[0].head, f.pulls[0].closed, f.pulls[0].merged = c1, true, true
			}
		}
		// The push already happened, so publishNew reports uncertain without creating PR #2.
		c2 := f.publish("one", r)
		head := f.out("-C", f.dir, "rev-parse", "HEAD")
		want(t, c2, `"outcome":"uncertain"`, `"commit":"`+head+`"`, `"remote_tip":"`+head+`"`)
		if len(f.pulls) != 1 || f.pushes != 2 {
			t.Error(len(f.pulls), f.pushes)
		}
		f.hooks.publishStep = nil
		next := finishing(r)
		next.ExpectedTip, next.Snapshot = head, f.snapshot(head)
		want(t, f.publish("one", next), `"pull_request_closed","field":"handle"`, "No pull request was opened", "Prepare a new workspace")
		if len(f.pulls) != 1 || f.pushes != 2 {
			t.Error(len(f.pulls), f.pushes)
		}
	})
	t.Run("closed and another opened before openPull", func(t *testing.T) {
		t.Parallel()
		f := newParallelPublishing(t)
		f.published(f.publish("one", f.request()))
		c1 := f.remote()
		f.put(filepath.Join(f.dir, "a.txt"), "more\n")
		r := f.request()
		f.hooks.publishStep = func(name string) {
			if name == "pushed" {
				f.pulls[0].head, f.pulls[0].closed = c1, true
				f.pulls = append(f.pulls, fakePull{branch: f.handle, head: f.remote()})
			}
		}
		want(t, f.publish("one", r), `"outcome":"ok"`, `"pull_request":2`)
		if len(f.pulls) != 2 || f.pushes != 2 {
			t.Error(len(f.pulls), f.pushes)
		}
	})
	t.Run("closed after push stopped before openPull", func(t *testing.T) {
		t.Parallel()
		f := newParallelPublishing(t)
		f.published(f.publish("one", f.request()))
		c1 := f.remote()
		f.put(filepath.Join(f.dir, "a.txt"), "more\n")
		r := f.request()
		f.stop("pushed", r)
		head := f.remote()
		f.pulls[0].head, f.pulls[0].closed, f.pulls[0].merged = c1, true, true
		next := finishing(r)
		next.ExpectedTip, next.Snapshot = head, f.snapshot(head)
		want(t, f.publish("one", next), `"pull_request_closed","field":"handle"`, "No pull request was opened", "Prepare a new workspace")
		if len(f.pulls) != 1 || f.pushes != 2 {
			t.Error(len(f.pulls), f.pushes)
		}
	})
}

// A kill before HEAD moves to a second commit keeps the first publication.
func TestPublishStoppedBeforeHead(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.published(f.publish("one", f.request()))
	first := f.remote()
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	f.stop("committed", f.request())
	f.out("-C", f.dir, "reset", "-q", "--soft", first) // As if HEAD never moved.
	next := f.request()
	want(t, f.publish("one", next), `"outcome":"ok"`, `"pull_request":1`)
}

// The record below an unfinished one was pushed once, also when it applies again.
func TestPublishStoppedBeforeHeadClosed(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.published(f.publish("one", f.request()))
	first := f.remote()
	f.git("-C", "owner/name.git", "update-ref", "-d", "refs/heads/"+f.handle)
	f.pulls = nil
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	f.stop("committed", f.request())
	f.out("-C", f.dir, "reset", "-q", "--soft", first) // As if HEAD never moved.
	next := f.request()
	want(t, f.publish("one", finishing(next)), "no longer has the commit")
	want(t, f.lanes(), `"unresolved":false`)
	if f.remote() != "" || f.pushes != 1 {
		t.Error(f.remote(), f.pushes)
	}
	want(t, f.publish("one", next), `"outcome":"ok"`)
}

// A HEAD that pr-guard did not make is refused, also on top of a publication.
func TestPublishOnOtherHead(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.published(f.publish("one", f.request()))
	head := f.remote()
	f.out("-C", f.dir, "-c", "user.name=a", "-c", "user.email=a@example.com",
		"commit", "-q", "--allow-empty", "-m", "own")
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	r := f.request() // With the snapshot of a preview.
	want(t, f.publish("one", r), "HEAD is not the commit")
	want(t, f.publish("one", finishing(r)), "is not the recorded one")
	if f.remote() != head || f.pushes != 1 {
		t.Error("pushed", f.remote(), f.pushes)
	}

	// Below it, an unfinished publication is finished without it.
	f = newParallelPublishing(t)
	f.stop("committed", f.request())
	head = f.head()
	f.git("-C", f.dir, "-c", "user.name=a", "-c", "user.email=a@example.invalid",
		"commit", "-q", "--allow-empty", "-m", "own")
	want(t, f.publish("one", finishing(f.request())), `"outcome":"ok"`, `"commit":"`+head+`"`)
	if f.remote() != head {
		t.Error("another commit is on the branch", f.remote())
	}
}

// No commit is made while another ref can take the place of the branch.
func TestPublishShadowed(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.git("-C", "owner/name.git", "update-ref", "refs/tags/refs/heads/"+f.handle, f.base)
	f.nothing(f.publish("one", r), "another ref of the remote")
}

// moveBranch puts a commit on the branch that the clone does not have.
func (f *publishing) moveBranch(parent string) string {
	f.t.Helper()
	tip := f.out("-C", "owner/name.git", "-c", "user.name=a", "-c", "user.email=a@example.com",
		"commit-tree", "-p", parent, "-m", "more", parent+"^{tree}")
	f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle, tip)
	return tip
}

func TestPublishOnUnknownTip(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	tip := f.moveBranch(f.base)
	f.put(filepath.Join(f.dir, "a.txt"), "content\n")
	want(t, f.publish("one", f.request()), "does not contain the expected tip", "prepare a new workspace")
	if f.commits() != "0" || f.remote() != tip || f.pushes != 0 {
		t.Error(f.commits(), f.pushes)
	}
}

// A closed record and a failed fetch prove nothing about the branch.
func TestPublishUnreadable(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.published(f.publish("one", r))
	f.moveBranch(f.remote())
	f.refuseFetch = true
	want(t, f.publish("one", finishing(r)), `"backend_unavailable"`)
	want(t, f.publish("one", finishing(f.request())), `"backend_unavailable"`)
}

func TestPublishInTarget(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.stop("pushed", r)
	f.git("-C", "owner/name.git", "update-ref", "refs/heads/main", f.remote())
	want(t, f.publish("one", finishing(r)), "target branch has the commit")
	if len(f.pulls) != 0 {
		t.Error(f.pulls)
	}
}

// A new change after a closed or merged pull request would open one that has the
// old commits again.
func TestPublishNewChangeAfterPull(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		end    func(f *publishing)
		closed bool
	}{
		"closed": {func(f *publishing) { f.pulls[0].closed = true }, true},
		// The target branch has the commit, the branch stays.
		"merged": {func(f *publishing) {
			f.git("-C", "owner/name.git", "update-ref", "refs/heads/main", f.remote())
			f.pulls[0].closed, f.pulls[0].merged = true, true
		}, true},
		// Squashed: only the pull request knows. The branch is deleted.
		"merged and deleted": {func(f *publishing) {
			f.pulls[0].head, f.pulls[0].closed, f.pulls[0].merged = f.remote(), true, true
			f.git("-C", "owner/name.git", "update-ref", "-d", "refs/heads/"+f.handle)
		}, true},
		"another one is open": {func(f *publishing) {
			f.pulls[0].closed = true
			f.pulls = append(f.pulls, fakePull{branch: f.handle, head: f.remote()})
		}, false},
		"of a fork": {func(f *publishing) { f.pulls[0].closed, f.pulls[0].fork = true, true }, false},
		"of another branch": {func(f *publishing) {
			f.pulls[0].closed, f.pulls[0].branch = true, "other"
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newParallelPublishing(t)
			f.published(f.publish("one", f.request()))
			test.end(f)
			f.put(filepath.Join(f.dir, "a.txt"), "more\n")
			r := f.request()
			tip, pulls := f.remote(), len(f.pulls)
			got := f.publish("one", r)
			if !test.closed {
				want(t, got, `"outcome":"ok"`)
				return
			}
			want(t, got, `"pull_request_closed","field":"handle"`, "Prepare a new workspace")
			if f.commits() != "1" || f.remote() != tip || f.pushes != 1 || len(f.pulls) != pulls {
				t.Error("an effect:", f.commits(), f.remote(), f.pushes, len(f.pulls))
			}
			want(t, f.lanes(), `"unresolved":false`)
		})
	}
}

// A push that the forge refuses says so, for a new commit and for a recorded one,
// and empty paths finish it when the cause is gone.
func TestPublishRefusedPush(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(f *publishing, on bool){
		"401":           func(f *publishing, on bool) { f.denyPush = map[bool]int{true: http.StatusUnauthorized}[on] },
		"403":           func(f *publishing, on bool) { f.denyPush = map[bool]int{true: http.StatusForbidden}[on] },
		"unknown token": func(f *publishing, on bool) { f.unknownWriter = on },
		"server rule": func(f *publishing, on bool) {
			hook := filepath.Join(f.root, "owner/name.git/hooks/pre-receive")
			if !on {
				if err := os.Remove(hook); err != nil {
					f.t.Fatal(err)
				}
				return
			}
			if err := os.MkdirAll(filepath.Dir(hook), 0o700); err != nil {
				f.t.Fatal(err)
			}
			f.put(hook, "#!/bin/sh\necho server-words >&2\nexit 1\n")
			if err := os.Chmod(hook, 0o700); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newParallelPublishing(t)
			r := f.request()
			set(f, true)
			refused := func(got string) {
				t.Helper()
				want(t, got, `"refused","reason":"requirements_not_met"`, "forge.write_token", "git reset --soft "+f.base)
				// Without a read, the reply says nothing about the branch.
				if strings.Contains(got, "has not changed") == (name == "unknown token") {
					t.Error("the branch:", got)
				}
				if strings.Contains(got, "server-words") || strings.Contains(got, f.url) {
					t.Error("the reply shows too much:", got)
				}
				if f.remote() != "" || len(f.pulls) != 0 || f.commits() != "1" {
					t.Error(f.remote(), f.pulls, f.commits())
				}
				want(t, f.lanes(), `"unresolved":true`)
			}
			refused(f.publish("one", r))
			refused(f.publish("one", finishing(r)))
			set(f, false)
			f.pushes = 0 // The server rule saw each push.
			f.published(f.publish("one", finishing(r)))
		})
	}
}

func TestPublishAndRefreshRunCommitChecksOnce(t *testing.T) {
	t.Parallel()
	lines := func(path string) int {
		t.Helper()
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(raw), "\n")
	}
	reset := func(paths ...string) {
		for _, p := range paths {
			os.Remove(p)
		}
	}

	f := newParallelPublishing(t)
	scanCount := filepath.Join(f.root, "scan.count")
	ruleCount := filepath.Join(f.root, "rule.count")
	f.script("scan", `echo 1 >>'`+scanCount+`'; if grep -rq secret commits files; then echo '{"version":1,"result":"refused","text":"x"}'
else echo '{"version":1,"result":"passed"}'; fi`)
	f.script("rule", `echo 1 >>'`+ruleCount+`'; if grep -rq forbidden files; then echo '{"version":1,"result":"refused","text":"a rule"}'
elif grep -rq broken files; then exit 7; else echo '{"version":1,"result":"passed"}'; fi`)

	// Normal publish runs rule once (commit) and scan twice (ScanTexts + Judge).
	f.published(f.publish("one", f.request()))
	if got := lines(ruleCount); got != 1 {
		t.Fatalf("publish rule count=%d, want 1", got)
	}
	if got := lines(scanCount); got != 2 {
		t.Fatalf("publish scan count=%d, want 2", got)
	}

	// Non-conflicting refresh runs each commit check once.
	reset(scanCount, ruleCount)
	f.put(filepath.Join(f.root, "seed", "other.txt"), "upstream\n")
	f.git("-C", "seed", "add", "other.txt")
	f.git("-C", "seed", "commit", "--quiet", "-m", "upstream")
	f.git("-C", "seed", "push", "--quiet", "../owner/name.git", "main")
	want(t, f.call(f.loaded(), "one", "refresh", `{"handle":"`+f.handle+`"}`), `"outcome":"ok"`)
	if got := lines(ruleCount); got != 1 {
		t.Fatalf("refresh rule count=%d, want 1", got)
	}
	if got := lines(scanCount); got != 1 {
		t.Fatalf("refresh scan count=%d, want 1", got)
	}

	// Retry via finish() keeps Judged nil and re-runs every check fresh.
	f2 := newParallelPublishing(t)
	scanCount2 := filepath.Join(f2.root, "scan.count")
	ruleCount2 := filepath.Join(f2.root, "rule.count")
	f2.script("scan", `echo 1 >>'`+scanCount2+`'; echo '{"version":1,"result":"passed"}'`)
	f2.script("rule", `echo 1 >>'`+ruleCount2+`'; echo '{"version":1,"result":"passed"}'`)
	f2.hooks.afterCommit = func(ctx context.Context) context.Context {
		ctx, cancel := context.WithTimeout(ctx, config.PushLimit)
		t.Cleanup(cancel)
		return ctx
	}
	r := f2.request()
	want(t, f2.publish("one", r), `"reason":"backend_unavailable"`, "Publish it with empty paths")
	reset(scanCount2, ruleCount2)
	f2.hooks.afterCommit = nil
	f2.published(f2.publish("one", finishing(r)))
	if got := lines(ruleCount2); got != 1 {
		t.Fatalf("retry rule count=%d, want 1", got)
	}
	if got := lines(scanCount2); got != 2 {
		t.Fatalf("retry scan count=%d, want 2", got)
	}
}

func TestPerRepositoryWorkspaceDirPublishRefreshHold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		withDefault bool
	}{
		{"override-only", false},
		{"mixed-root", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &holding{publishing: newParallelPublishing(t), result: "success"}
			f.more = f.serve
			defaultWork := filepath.Join(f.root, "work")
			overrideWork := filepath.Join(f.root, "override-work")
			cfgText := strings.Replace(f.configuration, "[forge]\n", "[forge]\nhold_label = \""+holdLabel+"\"\n", 1) +
				"required_checks = [\"test\"]\n"
			if !tc.withDefault {
				cfgText = strings.Replace(cfgText, "workspace_dir = \""+defaultWork+"\"\n", "", 1)
			}
			cfgText += "workspace_dir = \"" + overrideWork + "\"\n"
			f.configuration = cfgText

			got := f.call(f.loaded(), "one", "prepare", `{"repository":"sample"}`)
			handle := regexp.MustCompile(`work-[a-z0-9]+`).FindString(got)
			wantDir := filepath.Join(overrideWork, handle)
			want(t, got, `"outcome":"ok"`, `"path":"`+wantDir+`"`)
			if tc.withDefault {
				if _, err := os.Lstat(filepath.Join(defaultWork, handle)); !os.IsNotExist(err) {
					t.Fatalf("default work dir unexpectedly contains %s: %v", handle, err)
				}
			}
			f.handle = handle
			f.dir = wantDir
			f.put(filepath.Join(f.dir, "a.txt"), "content\n")

			f.published(f.publish("one", f.request()))
			f.head = f.remote()
			want(t, f.call(f.loaded(), "one", "refresh", `{"handle":"`+f.handle+`"}`), `"outcome":"ok"`)
			id := holdID(t, f.hold(""))
			want(t, f.release(id), `"outcome":"ok"`)
		})
	}
}
