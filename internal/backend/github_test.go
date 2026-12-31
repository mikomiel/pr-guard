//go:build linux || darwin

package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/open"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

const (
	ghReadToken  = "synthetic-gh-read-token"
	ghWriteToken = "synthetic-gh-write-token"
)

type ghPull struct {
	number int64
	branch string
	base   string
	title  string
	body   string
	head   string
	merged bool
}

type ghEvent struct {
	id    int64
	event string
	label string
}

type ghComment struct {
	id   int64
	body string
}

type ghBackend struct {
	t                 *testing.T
	root, state, work string
	readFile, wrFile  string
	scanScript        string
	apiURL, logURL    string
	logBuf            safeWriter

	mu            sync.Mutex
	pulls         []ghPull
	nextPull      int64
	pushAuth      []string
	logAuth       []string
	checkState    string // "failure", "pending", "success"
	mergeableNull bool
	prVersion     int
	notModified   int
	waitPolls     int
	holdOn        bool
	events        []ghEvent
	comments      []ghComment
	trackETags    bool
	sawWrite      bool
	preETags      map[string]bool
	staleINM      []string
	dependentBase string
}

func newGHBackend(t *testing.T) *ghBackend {
	t.Helper()
	root := t.TempDir()
	g := &ghBackend{
		t: t, root: root,
		state: filepath.Join(root, "state"), work: filepath.Join(root, "work"),
		readFile: filepath.Join(root, "read-token"), wrFile: filepath.Join(root, "write-token"),
		scanScript: filepath.Join(root, "scan"),
		logBuf:     safeWriter{w: io.Discard},
		nextPull:   1, checkState: "failure", preETags: map[string]bool{},
	}
	g.writeFile(g.readFile, ghReadToken+"\n", 0o600)
	g.writeFile(g.wrFile, ghWriteToken+"\n", 0o600)
	g.writeFile(g.scanScript, "#!/bin/sh\necho '{\"version\":1,\"result\":\"passed\"}'\n", 0o700)
	g.git("init", "--quiet", "--initial-branch=main", "seed")
	g.git("-C", "seed", "config", "user.name", "tester")
	g.git("-C", "seed", "config", "user.email", "tester@example.invalid")
	g.git("-C", "seed", "commit", "--quiet", "--allow-empty", "-m", "base")
	g.git("clone", "--quiet", "--bare", "seed", "owner/name.git")
	g.git("-C", "owner/name.git", "config", "http.receivepack", "true")

	logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.logAuth = append(g.logAuth, r.Header.Get("Authorization"))
		g.mu.Unlock()
		fmt.Fprintf(w, "step failed with %s boom\n", ghReadToken)
	}))
	t.Cleanup(logSrv.Close)
	g.logURL = logSrv.URL

	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	cgiGit := &cgi.Handler{Path: gitBin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			g.serveAPI(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			user, pass, _ := r.BasicAuth()
			g.mu.Lock()
			g.pushAuth = append(g.pushAuth, user+":"+pass)
			g.mu.Unlock()
		}
		cgiGit.ServeHTTP(w, r)
	}))
	t.Cleanup(apiSrv.Close)
	g.apiURL = apiSrv.URL
	return g
}

func (g *ghBackend) writeFile(path, body string, mode os.FileMode) {
	g.t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		g.t.Fatal(err)
	}
}

func (g *ghBackend) git(args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = g.root
	cmd.Env = append(withoutProxyEnv(os.Environ()), "GIT_CONFIG_NOSYSTEM=1", "HOME="+g.root)
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (g *ghBackend) branchSHA(branch string) string {
	cmd := exec.Command("git", "-C", "owner/name.git", "rev-parse", "--verify", "refs/heads/"+branch)
	cmd.Dir = g.root
	cmd.Env = append(withoutProxyEnv(os.Environ()), "GIT_CONFIG_NOSYSTEM=1", "HOME="+g.root)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (g *ghBackend) cfg(withWrite, withHold bool) *config.Config {
	g.t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "version = 1\nstate_dir = %q\nworkspace_dir = %q\nprincipal = \"agent\"\n[forge]\nkind = \"github\"\nurl = \"https://github.com\"\ntoken = { file = %q }\n", g.state, g.work, g.readFile)
	if withWrite {
		fmt.Fprintf(&b, "write_token = { file = %q }\n", g.wrFile)
	}
	if withHold {
		b.WriteString("hold_label = \"hold\"\n")
	}
	fmt.Fprintf(&b, "[[checks]]\nname = \"scan\"\ncommand = [%q]\n[[repositories]]\nalias = \"sample\"\nrepository = \"owner/name\"\nchecks = [\"scan\"]\nsecret_scan = \"scan\"\nrequired_checks = [\"ci\"]\n", g.scanScript)
	if withWrite {
		b.WriteString("delete_landed_branch = true\n")
	}
	path := filepath.Join(g.t.TempDir(), "config.toml")
	g.writeFile(path, b.String(), 0o600)
	cfg, err := config.Load(path)
	if err != nil {
		g.t.Fatal(err)
	}
	return cfg
}

func (g *ghBackend) ctx() context.Context {
	return withHooks(g.t.Context(), hooks{
		diagnostics:  &g.logBuf,
		pollInterval: 10 * time.Millisecond,
		openReader:   func(kind, _, tok string) (forge.Reader, error) { return open.LoopbackReader(kind, g.apiURL, tok) },
		cloneURL:     func(_, repo string) string { return workspace.CloneURL(g.apiURL, repo) },
	})
}

func (g *ghBackend) call(cfg *config.Config, op, args string) string {
	g.t.Helper()
	var out bytes.Buffer
	req := `{"version":1,"session":"one","operation":"` + op + `","arguments":` + args + `}`
	ctx := g.ctx()
	if err := Serve(cfg, strings.NewReader(req), &out, func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }); err != nil {
		g.t.Fatalf("%s: %v", op, err)
	}
	got := strings.TrimSuffix(out.String(), "\n")
	if strings.Contains(got, ghReadToken) || strings.Contains(got, ghWriteToken) || strings.Contains(got, g.apiURL) {
		g.t.Errorf("%s leaked secret or URL: %s", op, got)
	}
	return got
}

func (g *ghBackend) pullJSON(p ghPull, includeMergeable bool) map[string]any {
	sha := p.head
	if live := g.branchSHA(p.branch); live != "" && !p.merged {
		sha = live
	}
	state := "open"
	var mergedAt any
	if p.merged {
		state, mergedAt = "closed", "2026-01-01T00:00:00Z"
	}
	m := map[string]any{
		"number": p.number, "state": state, "merged": p.merged, "merged_at": mergedAt,
		"draft": false, "title": p.title, "body": p.body, "updated_at": "2026-01-01T00:00:00Z",
		"head": map[string]any{"ref": p.branch, "sha": sha, "repo": map[string]any{"full_name": "owner/name"}},
		"base": map[string]any{"ref": p.base, "repo": map[string]any{"full_name": "owner/name"}},
	}
	if includeMergeable {
		if g.mergeableNull {
			m["mergeable"] = nil
		} else {
			m["mergeable"] = true
		}
	}
	return m
}

func (g *ghBackend) recordETag(w http.ResponseWriter, r *http.Request, key string) {
	if !g.trackETags {
		return
	}
	if r.Method == http.MethodGet {
		if g.sawWrite && g.preETags[r.Header.Get("If-None-Match")] {
			g.staleINM = append(g.staleINM, key+":"+r.Header.Get("If-None-Match"))
		}
		etag := `"pre-` + key + `"`
		if g.sawWrite {
			etag = `"post-` + key + `"`
		} else {
			g.preETags[etag] = true
		}
		w.Header().Set("ETag", etag)
	}
}

func (g *ghBackend) serveAPI(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/repos/owner/name")
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Method == http.MethodPost && g.trackETags && strings.HasPrefix(path, "/issues/") {
		g.sawWrite = true
	}
	writeJSON := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	switch {
	case path == "" && r.Method == http.MethodGet:
		writeJSON(http.StatusOK, map[string]any{"full_name": "owner/name"})
	case path == "/pulls" && r.Method == http.MethodPost:
		var in struct{ Head, Base, Title, Body string }
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
		p := ghPull{number: g.nextPull, branch: in.Head, base: in.Base, title: in.Title, body: in.Body, head: g.branchSHA(in.Head)}
		g.nextPull++
		g.pulls = append(g.pulls, p)
		writeJSON(http.StatusCreated, g.pullJSON(p, true))
	case path == "/pulls" && r.Method == http.MethodGet:
		q, rows := r.URL.Query(), []any{}
		if q.Get("head") == "" && q.Get("state") == "open" && q.Get("base") != "" {
			if g.dependentBase != "" && q.Get("base") == g.dependentBase {
				rows = append(rows, g.pullJSON(ghPull{number: 99, branch: "dep", base: g.dependentBase, title: "dep", head: g.branchSHA("main")}, false))
			}
			writeJSON(http.StatusOK, rows)
			return
		}
		head := strings.TrimPrefix(q.Get("head"), "owner:")
		for _, p := range g.pulls {
			if p.branch == head && (q.Get("base") == "" || p.base == q.Get("base")) {
				rows = append(rows, g.pullJSON(p, false))
			}
		}
		writeJSON(http.StatusOK, rows)
	case strings.HasPrefix(path, "/pulls/") && r.Method == http.MethodGet:
		rest := strings.TrimPrefix(path, "/pulls/")
		if n, err := strconv.ParseInt(rest, 10, 64); err == nil {
			i := slices.IndexFunc(g.pulls, func(p ghPull) bool { return p.number == n })
			if i < 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if g.waitPolls >= 0 && n == 1 && g.pulls[i].merged == false {
				if g.waitPolls == 0 && g.mergeableNull {
					g.waitPolls = 1
					writeJSON(http.StatusOK, g.pullJSON(g.pulls[i], true))
					return
				}
				if g.waitPolls == 1 && g.mergeableNull {
					g.mergeableNull, g.prVersion, g.waitPolls = false, g.prVersion+1, 2
					w.Header().Set("ETag", fmt.Sprintf(`"pr-%d"`, g.prVersion))
					writeJSON(http.StatusOK, g.pullJSON(g.pulls[i], true))
					return
				}
				if g.waitPolls == 2 && r.Header.Get("If-None-Match") == fmt.Sprintf(`"pr-%d"`, g.prVersion) {
					g.notModified, g.checkState, g.waitPolls = g.notModified+1, "success", 3
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			writeJSON(http.StatusOK, g.pullJSON(g.pulls[i], true))
			return
		}
		switch {
		case strings.HasSuffix(rest, "/requested_reviewers"):
			writeJSON(http.StatusOK, map[string]any{"users": []any{}, "teams": []any{}})
		default:
			writeJSON(http.StatusOK, []any{})
		}
	case strings.HasSuffix(path, "/check-suites"):
		writeJSON(http.StatusOK, map[string]any{"total_count": 1})
	case strings.HasSuffix(path, "/check-runs"):
		sha := strings.Split(strings.TrimPrefix(path, "/commits/"), "/")[0]
		status, conc := "completed", g.checkState
		if g.checkState == "pending" {
			status, conc = "in_progress", ""
		}
		writeJSON(http.StatusOK, map[string]any{"total_count": 1, "check_runs": []any{map[string]any{
			"id": 301, "name": "ci", "head_sha": sha, "status": status, "conclusion": conc,
			"check_suite": map[string]any{"id": 201},
		}}})
	case strings.HasSuffix(path, "/status"):
		sha := strings.Split(strings.TrimPrefix(path, "/commits/"), "/")[0]
		writeJSON(http.StatusOK, map[string]any{"total_count": 0, "sha": sha, "statuses": []any{}})
	case path == "/actions/runs":
		sha := r.URL.Query().Get("head_sha")
		status, conc := "completed", g.checkState
		if g.checkState == "pending" {
			status, conc = "in_progress", ""
		}
		writeJSON(http.StatusOK, map[string]any{"total_count": 1, "workflow_runs": []any{map[string]any{
			"id": 101, "name": "CI", "head_sha": sha, "head_branch": "feat", "event": "pull_request",
			"status": status, "conclusion": conc, "run_attempt": 1, "run_started_at": "2026-01-01T00:00:00Z",
			"workflow_id": 11, "check_suite_id": 201, "head_repository": map[string]any{"id": 99},
		}}})
	case path == "/actions/runs/101":
		sha := g.branchSHA(g.pulls[0].branch)
		writeJSON(http.StatusOK, map[string]any{"id": 101, "run_attempt": 1, "head_sha": sha, "event": "pull_request",
			"repository": map[string]any{"full_name": "owner/name"}, "pull_requests": []any{map[string]any{"number": 1}}})
	case path == "/actions/runs/101/attempts/1/jobs":
		sha := g.branchSHA(g.pulls[0].branch)
		writeJSON(http.StatusOK, map[string]any{"total_count": 1, "jobs": []any{map[string]any{
			"id": 301, "run_id": 101, "run_attempt": 1, "name": "ci", "head_sha": sha,
			"status": "completed", "conclusion": g.checkState, "started_at": "2026-01-01T00:00:01Z",
		}}})
	case path == "/actions/jobs/301/logs":
		w.Header().Set("Location", g.logURL+"/job-301.log")
		w.WriteHeader(http.StatusFound)
	case path == "/labels":
		g.recordETag(w, r, "labels")
		writeJSON(http.StatusOK, []any{map[string]any{"id": 5, "name": "hold"}})
	case path == "/issues/1/labels" && r.Method == http.MethodGet:
		g.recordETag(w, r, "issue-labels")
		labels := []any{}
		if g.holdOn {
			labels = append(labels, map[string]any{"id": 5, "name": "hold"})
		}
		writeJSON(http.StatusOK, labels)
	case path == "/issues/1/labels" && r.Method == http.MethodPost:
		g.holdOn = true
		g.events = append(g.events, ghEvent{id: int64(len(g.events) + 1), event: "labeled", label: "hold"})
		writeJSON(http.StatusOK, []any{map[string]any{"id": 5, "name": "hold"}})
	case path == "/issues/1/labels/hold" && r.Method == http.MethodDelete:
		g.holdOn = false
		g.events = append(g.events, ghEvent{id: int64(len(g.events) + 1), event: "unlabeled", label: "hold"})
		w.WriteHeader(http.StatusNoContent)
	case path == "/issues/1/events":
		g.recordETag(w, r, "events")
		rows := []any{}
		for _, e := range g.events {
			rows = append(rows, map[string]any{"id": e.id, "event": e.event, "actor": map[string]any{"id": 1}, "label": map[string]any{"name": e.label}})
		}
		writeJSON(http.StatusOK, rows)
	case path == "/issues/1/comments" && r.Method == http.MethodGet:
		g.recordETag(w, r, "comments")
		rows := []any{}
		for _, c := range g.comments {
			rows = append(rows, map[string]any{"id": c.id, "body": c.body, "user": map[string]any{"id": 1}})
		}
		writeJSON(http.StatusOK, rows)
	case path == "/issues/1/comments" && r.Method == http.MethodPost:
		var in struct{ Body string }
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
		c := ghComment{id: int64(len(g.comments) + 1), body: in.Body}
		g.comments = append(g.comments, c)
		writeJSON(http.StatusCreated, map[string]any{"id": c.id, "body": c.body, "user": map[string]any{"id": 1}})
	case strings.HasPrefix(path, "/issues/comments/"):
		n, _ := strconv.ParseInt(strings.TrimPrefix(path, "/issues/comments/"), 10, 64)
		i := slices.IndexFunc(g.comments, func(c ghComment) bool { return c.id == n })
		if i < 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(http.StatusOK, map[string]any{"id": g.comments[i].id, "body": g.comments[i].body})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *ghBackend) prepareAndPreview(cfg *config.Config, content string) (string, contract.Report) {
	g.t.Helper()
	want(g.t, g.call(cfg, "prepare", `{"repository":"sample"}`), `"outcome":"ok"`)
	var lanes struct{ Data contract.LaneList }
	if err := json.Unmarshal([]byte(g.call(cfg, "lanes", `{}`)), &lanes); err != nil || len(lanes.Data.Lanes) == 0 {
		g.t.Fatalf("lanes: %+v %v", lanes, err)
	}
	handle := lanes.Data.Lanes[len(lanes.Data.Lanes)-1].Handle
	g.writeFile(filepath.Join(g.work, handle, "a.txt"), content, 0o600)
	var prev struct{ Data contract.Report }
	got := g.call(cfg, "preview", `{"handle":"`+handle+`"}`)
	want(g.t, got, `"outcome":"ok"`)
	if err := json.Unmarshal([]byte(got), &prev); err != nil {
		g.t.Fatal(err)
	}
	return handle, prev.Data
}

func (g *ghBackend) publish(cfg *config.Config, handle string, prev contract.Report, title string) string {
	g.t.Helper()
	args, _ := json.Marshal(contract.PublishRequest{
		Handle: handle, Base: prev.Base, ExpectedTip: prev.Tip,
		Snapshot: prev.Snapshot, Paths: []string{"a.txt"}, Title: title,
	})
	return g.call(cfg, "publish", string(args))
}

func TestGitHubBackendSuite(t *testing.T) {
	t.Parallel()
	g := newGHBackend(t)
	cfgNoWrite, cfgNoHold, cfg := g.cfg(false, false), g.cfg(true, false), g.cfg(true, true)

	// 1. Probe succeeds and redacts tokens and URLs.
	report := Probe(g.ctx(), cfg)
	rawProbe, _ := json.Marshal(report)
	if report.Outcome != contract.OK || report.Forge != "github" || report.WriteToken != "ok" ||
		len(report.Repositories) != 1 || report.Repositories[0].Status != "ok" ||
		strings.Contains(string(rawProbe), ghReadToken) || strings.Contains(string(rawProbe), ghWriteToken) {
		t.Fatalf("probe: %s", rawProbe)
	}

	// 2. Workspace lifecycle: prepare -> lanes -> preview -> publish.
	h1, prev1 := g.prepareAndPreview(cfg, "ours\n")
	want(t, g.publish(cfgNoWrite, h1, prev1, "Add a.txt"), `"reason":"backend_unavailable"`)
	pub := g.publish(cfg, h1, prev1, "Add a.txt")
	want(t, pub, `"outcome":"ok"`, `"pull_request":1`)
	g.mu.Lock()
	if !slices.Contains(g.pushAuth, "x-access-token:"+ghWriteToken) {
		t.Fatalf("pushAuth=%q", g.pushAuth)
	}
	g.mu.Unlock()

	// 3. Reads & ci_status with 302 job log redirect without Authorization.
	want(t, g.call(cfg, "status", `{"pull_request":1}`), `"conclusion":"failure"`)
	want(t, g.call(cfg, "publish_requirements", `{"pull_request":1}`), `"name":"ci"`)
	want(t, g.call(cfg, "workflow_status", `{"pull_request":1}`), `"next_step":"fix_checks"`)
	ci := g.call(cfg, "ci_status", `{"pull_request":1}`)
	want(t, ci, `"run":101`, `"attempt":1`, `"excerpt":"step failed with [removed] boom"`)
	g.mu.Lock()
	if !slices.Equal(g.logAuth, []string{""}) {
		t.Fatalf("logAuth=%q", g.logAuth)
	}
	g.mu.Unlock()

	// 4. wait_event: refused without until; settles via 304 Not Modified.
	want(t, g.call(cfg, "wait_event", `{"pull_request":1,"after":0,"timeout_ms":500}`), `"reason":"backend_unavailable"`)
	g.mu.Lock()
	g.checkState, g.mergeableNull, g.waitPolls = "pending", true, 0
	g.mu.Unlock()
	want(t, g.call(cfg, "wait_event", `{"pull_request":1,"after":0,"timeout_ms":2000,"until":"settled"}`), `"event":"settled"`)
	g.mu.Lock()
	if g.notModified < 1 {
		t.Fatalf("expected 304 Not Modified during wait_event, got %d", g.notModified)
	}
	g.mu.Unlock()

	// 5. refresh + resolve across remote conflict on main.
	g.writeFile(filepath.Join(g.root, "seed", "a.txt"), "theirs\n", 0o600)
	g.git("-C", "seed", "add", "a.txt")
	g.git("-C", "seed", "commit", "--quiet", "-m", "conflict")
	g.git("-C", "seed", "push", "--quiet", filepath.Join(g.root, "owner/name.git"), "main")
	want(t, g.call(cfg, "refresh", `{"handle":"`+h1+`"}`), `"outcome":"ok"`, `"state":"resolving"`, `"paths":["a.txt"]`)
	g.writeFile(filepath.Join(g.work, h1, "a.txt"), "resolved\n", 0o600)
	want(t, g.call(cfg, "resolve", `{"handle":"`+h1+`","step":"complete"}`), `"outcome":"ok"`, `"state":"updated"`)
	want(t, g.call(cfg, "refresh", `{"handle":"`+h1+`"}`), `"outcome":"ok"`, `"state":"current"`)

	// 6. hold + release_hold + shared ETag cache invalidation.
	if ops := Workspace(cfgNoHold); slices.Contains(ops, contract.OpHold) || slices.Contains(ops, contract.OpReleaseHold) {
		t.Fatalf("hold exposed without hold_label: %v", ops)
	}
	head1 := g.branchSHA(h1)
	want(t, g.call(cfgNoHold, "hold", `{"handle":"`+h1+`","head":"`+head1+`"}`), `"reason":"backend_unavailable"`)
	g.mu.Lock()
	g.trackETags, g.sawWrite, g.preETags, g.staleINM = true, false, map[string]bool{}, nil
	g.mu.Unlock()
	placed := g.call(cfg, "hold", `{"handle":"`+h1+`","head":"`+head1+`","reason":"Wait."}`)
	want(t, placed, `"outcome":"ok"`)
	g.mu.Lock()
	if !g.sawWrite || len(g.staleINM) != 0 {
		t.Fatalf("sawWrite=%t staleINM=%q", g.sawWrite, g.staleINM)
	}
	g.trackETags = false
	g.mu.Unlock()
	var holdResp struct{ Data contract.PlacedHold }
	if err := json.Unmarshal([]byte(placed), &holdResp); err != nil {
		t.Fatal(err)
	}
	want(t, g.call(cfg, "workflow_status", `{"pull_request":1}`), `"next_step":"release_hold"`)
	rel := g.call(cfg, "release_hold", fmt.Sprintf(`{"handle":%q,"head":%q,"hold":%d}`, h1, head1, holdResp.Data.Hold))
	want(t, rel, `"outcome":"ok"`, `"remaining":"none"`)
	want(t, g.call(cfg, "workflow_status", `{"pull_request":1}`), `"next_step":"ask_maintainer"`)

	// 7. retire with delete_landed_branch: open refuses, dependent keeps, empty deletes.
	want(t, g.call(cfg, "retire", `{"handle":"`+h1+`"}`), `"reason":"pull_request_open"`)
	g.git("-C", "owner/name.git", "update-ref", "refs/heads/main", head1)
	g.mu.Lock()
	g.pulls[0].merged, g.dependentBase, g.pushAuth = true, h1, nil
	g.mu.Unlock()
	want(t, g.call(cfg, "retire", `{"handle":"`+h1+`"}`), `"outcome":"ok"`, `"kept":[]`)
	if g.branchSHA(h1) != head1 {
		t.Fatal("branch deleted or changed despite open dependent PR")
	}
	g.mu.Lock()
	if len(g.pushAuth) != 0 {
		t.Fatalf("unexpected push during dependent-PR retire: %q", g.pushAuth)
	}
	g.mu.Unlock()
	h2, prev2 := g.prepareAndPreview(cfg, "second\n")
	want(t, g.publish(cfg, h2, prev2, "Add second"), `"outcome":"ok"`, `"pull_request":2`)
	head2 := g.branchSHA(h2)
	g.git("-C", "owner/name.git", "update-ref", "refs/heads/main", head2)
	g.mu.Lock()
	g.pulls[1].merged, g.dependentBase, g.pushAuth = true, "", nil
	g.mu.Unlock()
	want(t, g.call(cfg, "retire", `{"handle":"`+h2+`"}`), `"outcome":"ok"`)
	if got := g.branchSHA(h2); got != "" {
		t.Fatalf("expected branch %s deleted, got %s", h2, got)
	}
	g.mu.Lock()
	if !slices.Contains(g.pushAuth, "x-access-token:"+ghWriteToken) {
		t.Fatalf("delete pushAuth=%q", g.pushAuth)
	}
	g.mu.Unlock()
}
