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
	"net/url"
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
)

const (
	glPrefix     = "/gitlab"
	glRepo       = "group/subgroup/project"
	glEscRepo    = "group%2Fsubgroup%2Fproject"
	glAPIRoot    = glPrefix + "/api/v4/projects/" + glEscRepo
	glProjectID  = 42
	glReadToken  = "synthetic-gl-read-token"
	glWriteToken = "synthetic-gl-write-token"
)

type glPull struct {
	number                          int64
	branch, base, title, body, head string
	state                           string
}

type glEvent struct {
	id     int64
	action string
}

type glNote struct {
	id   int64
	body string
}

type glBackend struct {
	t                                    *testing.T
	root, state, work, bareDir           string
	readFile, wrFile, scanScript         string
	srvURL, apiURL                       string
	logBuf                               safeWriter
	mu                                   sync.Mutex
	pulls                                []glPull
	nextPull                             int64
	mrCreates                            int
	pushAuth                             []string
	checkState, mergeStatus, staleMRSHA  string
	allowFailure, waitActive, flipStatus bool
	reviewerState, dependentBase         string
	waitPolls                            int
	holdOn                               bool
	events                               []glEvent
	notes                                []glNote
	putPayloads                          []map[string]string
}

func newGLBackend(t *testing.T) *glBackend {
	t.Helper()
	root := t.TempDir()
	g := &glBackend{
		t: t, root: root, state: filepath.Join(root, "state"), work: filepath.Join(root, "work"),
		bareDir: filepath.Join(root, "gitlab", glRepo+".git"), readFile: filepath.Join(root, "read-token"),
		wrFile: filepath.Join(root, "write-token"), scanScript: filepath.Join(root, "scan"),
		logBuf: safeWriter{w: io.Discard}, nextPull: 1,
		checkState: "failed", allowFailure: true, mergeStatus: "mergeable",
	}
	g.writeFile(g.readFile, glReadToken+"\n", 0o600)
	g.writeFile(g.wrFile, glWriteToken+"\n", 0o600)
	g.writeFile(g.scanScript, "#!/bin/sh\necho '{\"version\":1,\"result\":\"passed\"}'\n", 0o700)
	g.git("init", "--quiet", "--initial-branch=main", "seed")
	g.git("-C", "seed", "config", "user.name", "tester")
	g.git("-C", "seed", "config", "user.email", "tester@example.invalid")
	g.git("-C", "seed", "commit", "--quiet", "--allow-empty", "-m", "base")
	g.git("clone", "--quiet", "--bare", "seed", g.bareDir)
	g.git("-C", g.bareDir, "config", "http.receivepack", "true")

	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	cgiGit := &cgi.Handler{Path: gitBin, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, glPrefix+"/api/v4/") {
			reqPath, _, _ := strings.Cut(r.RequestURI, "?")
			if !strings.HasPrefix(reqPath, glAPIRoot) || !strings.HasPrefix(r.URL.EscapedPath(), glAPIRoot) {
				t.Errorf("API path did not preserve %%2F: uri=%q escaped=%q", r.RequestURI, r.URL.EscapedPath())
				w.WriteHeader(http.StatusNotFound)
				return
			}
			wantTok := glWriteToken
			if r.Method == http.MethodGet {
				wantTok = glReadToken
			}
			if r.Header.Get("PRIVATE-TOKEN") != wantTok {
				t.Errorf("%s %s: bad PRIVATE-TOKEN", r.Method, r.URL.EscapedPath())
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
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
	t.Cleanup(srv.Close)
	g.srvURL, g.apiURL = srv.URL, srv.URL+glPrefix
	return g
}

func (g *glBackend) writeFile(path, body string, mode os.FileMode) {
	g.t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		g.t.Fatal(err)
	}
}

func (g *glBackend) git(args ...string) string {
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

func (g *glBackend) branchSHA(branch string) string {
	cmd := exec.Command("git", "-C", g.bareDir, "rev-parse", "--verify", "refs/heads/"+branch)
	cmd.Dir = g.root
	cmd.Env = append(withoutProxyEnv(os.Environ()), "GIT_CONFIG_NOSYSTEM=1", "HOME="+g.root)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (g *glBackend) cfg(withWrite, withHold bool) *config.Config {
	g.t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "version = 1\nstate_dir = %q\nworkspace_dir = %q\nprincipal = \"agent\"\n[forge]\nkind = \"gitlab\"\nurl = %q\ntoken = { file = %q }\n",
		g.state, g.work, g.apiURL, g.readFile)
	if withWrite {
		fmt.Fprintf(&b, "write_token = { file = %q }\n", g.wrFile)
	}
	if withHold {
		b.WriteString("hold_label = \"hold\"\n")
	}
	fmt.Fprintf(&b, "[[checks]]\nname = \"scan\"\ncommand = [%q]\n[[repositories]]\nalias = \"sample\"\nrepository = %q\nchecks = [\"scan\"]\nsecret_scan = \"scan\"\nrequired_checks = [\"ci\"]\n",
		g.scanScript, glRepo)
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

func (g *glBackend) ctx() context.Context {
	return withHooks(g.t.Context(), hooks{diagnostics: &g.logBuf, pollInterval: 10 * time.Millisecond})
}

func (g *glBackend) call(cfg *config.Config, op, args string) string {
	g.t.Helper()
	var out bytes.Buffer
	req := `{"version":1,"session":"one","operation":"` + op + `","arguments":` + args + `}`
	ctx := g.ctx()
	if err := Serve(cfg, strings.NewReader(req), &out, func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }); err != nil {
		g.t.Fatalf("%s: %v", op, err)
	}
	got := strings.TrimSuffix(out.String(), "\n")
	if strings.Contains(got, glReadToken) || strings.Contains(got, glWriteToken) || strings.Contains(got, g.srvURL) {
		g.t.Errorf("%s leaked secret or URL: %s", op, got)
	}
	return got
}

func (g *glBackend) mrJSON(p glPull) map[string]any {
	sha := p.head
	if p.state == "opened" {
		if p.number == 1 && g.staleMRSHA != "" {
			sha = g.staleMRSHA
		} else if live := g.branchSHA(p.branch); live != "" {
			sha = live
		}
	}
	labels := []string{}
	if p.number == 1 && g.holdOn {
		labels = append(labels, "hold")
	}
	return map[string]any{
		"iid": p.number, "state": p.state, "draft": false, "sha": sha,
		"source_branch": p.branch, "target_branch": p.base,
		"source_project_id": glProjectID, "target_project_id": glProjectID,
		"has_conflicts": false, "detailed_merge_status": g.mergeStatus,
		"updated_at": "2026-01-01T00:00:00Z", "title": p.title, "description": p.body, "labels": labels,
	}
}

func (g *glBackend) noteJSON(n glNote) map[string]any {
	return map[string]any{"id": n.id, "body": n.body, "system": false, "created_at": "2026-01-01T00:00:00Z", "author": map[string]any{"id": 1}}
}

func (g *glBackend) serveAPI(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), glAPIRoot)
	g.mu.Lock()
	defer g.mu.Unlock()
	writeJSON := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	writeList := func(rows []any) { w.Header().Set("X-Total", strconv.Itoa(len(rows))); writeJSON(http.StatusOK, rows) }
	switch {
	case path == "" && r.Method == http.MethodGet:
		writeJSON(http.StatusOK, map[string]any{"id": glProjectID, "path_with_namespace": glRepo})
	case strings.HasPrefix(path, "/repository/branches/") && r.Method == http.MethodGet:
		branch, err := url.PathUnescape(strings.TrimPrefix(path, "/repository/branches/"))
		sha := g.branchSHA(branch)
		if err != nil || sha == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(http.StatusOK, map[string]any{"name": branch, "commit": map[string]any{"id": sha}})
	case strings.HasPrefix(path, "/repository/commits/") && strings.HasSuffix(path, "/statuses") && r.Method == http.MethodGet:
		sha := strings.Split(strings.TrimPrefix(path, "/repository/commits/"), "/")[0]
		state := g.checkState
		if g.flipStatus {
			g.flipStatus, g.checkState, g.waitActive = false, "success", false
		}
		writeList([]any{map[string]any{"id": 10, "name": "ci", "status": state, "sha": sha, "allow_failure": g.allowFailure}})
	case path == "/merge_requests" && r.Method == http.MethodPost:
		var in map[string]string
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
		p := glPull{number: g.nextPull, branch: in["source_branch"], base: in["target_branch"],
			title: in["title"], body: in["description"], head: g.branchSHA(in["source_branch"]), state: "opened"}
		g.nextPull++
		g.mrCreates++
		g.pulls = append(g.pulls, p)
		writeJSON(http.StatusCreated, g.mrJSON(p))
	case path == "/merge_requests" && r.Method == http.MethodGet:
		q, rows := r.URL.Query(), []any{}
		if q.Get("source_branch") == "" && q.Get("state") == "opened" && q.Get("target_branch") != "" {
			if g.dependentBase != "" && q.Get("target_branch") == g.dependentBase {
				rows = append(rows, g.mrJSON(glPull{number: 99, branch: "dep", base: g.dependentBase, title: "dep", head: g.branchSHA("main"), state: "opened"}))
			}
			writeList(rows)
			return
		}
		src, dst, state := q.Get("source_branch"), q.Get("target_branch"), q.Get("state")
		for _, p := range g.pulls {
			if (src == "" || p.branch == src) && (dst == "" || p.base == dst) && (state == "all" || state == "" || p.state == state) {
				rows = append(rows, g.mrJSON(p))
			}
		}
		writeList(rows)
	case strings.HasPrefix(path, "/merge_requests/"):
		g.serveMR(w, r, strings.TrimPrefix(path, "/merge_requests/"), writeJSON, writeList)
	case path == "/labels" && r.Method == http.MethodGet:
		if r.URL.Query().Get("include_ancestor_groups") != "true" {
			g.t.Errorf("/labels missing include_ancestor_groups=true: %q", r.URL.RawQuery)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeList([]any{map[string]any{"id": 5, "name": "hold"}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *glBackend) serveMR(w http.ResponseWriter, r *http.Request, rest string, writeJSON func(int, any), writeList func([]any)) {
	numStr, sub, _ := strings.Cut(rest, "/")
	num, err := strconv.ParseInt(numStr, 10, 64)
	i := slices.IndexFunc(g.pulls, func(p glPull) bool { return p.number == num })
	if err != nil || i < 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch {
	case sub == "" && r.Method == http.MethodGet:
		if g.waitActive && num == 1 {
			if g.waitPolls == 0 {
				g.waitPolls = 1
			} else if g.waitPolls == 1 {
				g.waitPolls, g.mergeStatus, g.flipStatus = 2, "mergeable", true
			}
		}
		writeJSON(http.StatusOK, g.mrJSON(g.pulls[i]))
	case sub == "" && r.Method == http.MethodPut:
		var in map[string]string
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
		g.putPayloads = append(g.putPayloads, in)
		if in["add_labels"] == "hold" {
			g.holdOn = true
			g.events = append(g.events, glEvent{id: int64(len(g.events) + 1), action: "add"})
		}
		if in["remove_labels"] == "hold" {
			g.holdOn = false
			g.events = append(g.events, glEvent{id: int64(len(g.events) + 1), action: "remove"})
		}
		writeJSON(http.StatusOK, g.mrJSON(g.pulls[i]))
	case sub == "reviewers" && r.Method == http.MethodGet:
		rows := []any{}
		if g.reviewerState != "" {
			rows = append(rows, map[string]any{"state": g.reviewerState, "user": map[string]any{"id": 2}})
		}
		writeList(rows)
	case sub == "resource_label_events" && r.Method == http.MethodGet:
		rows := []any{}
		for _, e := range g.events {
			rows = append(rows, map[string]any{"id": e.id, "action": e.action, "label": map[string]any{"id": 5, "name": "hold"}, "user": map[string]any{"id": 1}})
		}
		writeList(rows)
	case sub == "notes" && r.Method == http.MethodGet:
		rows := []any{}
		for _, n := range g.notes {
			rows = append(rows, g.noteJSON(n))
		}
		writeList(rows)
	case sub == "notes" && r.Method == http.MethodPost:
		var in map[string]string
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in)
		n := glNote{id: int64(len(g.notes) + 1), body: in["body"]}
		g.notes = append(g.notes, n)
		writeJSON(http.StatusCreated, g.noteJSON(n))
	case strings.HasPrefix(sub, "notes/") && r.Method == http.MethodGet:
		nid, _ := strconv.ParseInt(strings.TrimPrefix(sub, "notes/"), 10, 64)
		j := slices.IndexFunc(g.notes, func(n glNote) bool { return n.id == nid })
		if j < 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(http.StatusOK, g.noteJSON(g.notes[j]))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *glBackend) prepareAndPreview(cfg *config.Config, content string) (string, contract.Report) {
	g.t.Helper()
	prepRaw := g.call(cfg, "prepare", `{"repository":"sample"}`)
	want(g.t, prepRaw, `"outcome":"ok"`)
	var prep struct{ Data contract.Prepared }
	if err := json.Unmarshal([]byte(prepRaw), &prep); err != nil || prep.Data.Handle == "" {
		g.t.Fatalf("prepare: %s %v", prepRaw, err)
	}
	handle := prep.Data.Handle
	var lanes struct{ Data contract.LaneList }
	if err := json.Unmarshal([]byte(g.call(cfg, "lanes", `{}`)), &lanes); err != nil ||
		!slices.ContainsFunc(lanes.Data.Lanes, func(l contract.Lane) bool { return l.Handle == handle }) {
		g.t.Fatalf("lanes missing %s: %+v %v", handle, lanes, err)
	}
	g.writeFile(filepath.Join(g.work, handle, "a.txt"), content, 0o600)
	var prev struct{ Data contract.Report }
	got := g.call(cfg, "preview", `{"handle":"`+handle+`"}`)
	want(g.t, got, `"outcome":"ok"`)
	if err := json.Unmarshal([]byte(got), &prev); err != nil {
		g.t.Fatal(err)
	}
	return handle, prev.Data
}

func (g *glBackend) publish(cfg *config.Config, handle string, prev contract.Report, title, body string) string {
	g.t.Helper()
	args, _ := json.Marshal(contract.PublishRequest{
		Handle: handle, Base: prev.Base, ExpectedTip: prev.Tip,
		Snapshot: prev.Snapshot, Paths: []string{"a.txt"}, Title: title, Body: body,
	})
	return g.call(cfg, "publish", string(args))
}

func TestGitLabBackendSuite(t *testing.T) {
	t.Parallel()
	g := newGLBackend(t)
	cfgNoWrite, cfgNoHold, cfg := g.cfg(false, false), g.cfg(true, false), g.cfg(true, true)

	// 1. Probe succeeds and redacts tokens and server URL.
	report := Probe(g.ctx(), cfg)
	rawProbe, _ := json.Marshal(report)
	if report.Outcome != contract.OK || report.Forge != "gitlab" || report.WriteToken != "ok" ||
		len(report.Repositories) != 1 || report.Repositories[0].Status != "ok" ||
		strings.Contains(string(rawProbe), glReadToken) || strings.Contains(string(rawProbe), glWriteToken) ||
		strings.Contains(string(rawProbe), g.srvURL) {
		t.Fatalf("probe: %s", rawProbe)
	}

	// 2. Workspace lifecycle: prepare -> lanes -> preview -> publish, plus quick-action refusal.
	h1, prev1 := g.prepareAndPreview(cfg, "ours\n")
	want(t, g.publish(cfgNoWrite, h1, prev1, "Add a.txt", ""), `"reason":"backend_unavailable"`)
	want(t, g.publish(cfg, h1, prev1, "Add a.txt", ""), `"outcome":"ok"`, `"pull_request":1`)
	g.mu.Lock()
	if !slices.Contains(g.pushAuth, "x-access-token:"+glWriteToken) {
		t.Fatalf("pushAuth=%q", g.pushAuth)
	}
	createsBefore := g.mrCreates
	g.mu.Unlock()
	// Quick action in publish body is refused by CreatePull before any POST /merge_requests;
	// backend/publish.go already pushed the branch and maps CreatePull ErrRefused to uncertain.
	hQA, prevQA := g.prepareAndPreview(cfg, "qa\n")
	qaResp := g.publish(cfg, hQA, prevQA, "QA", "/close")
	want(t, qaResp, `"outcome":"uncertain"`)
	if strings.Contains(qaResp, `"pull_request":`) {
		t.Fatalf("unexpected pull_request for quick action: %s", qaResp)
	}
	g.mu.Lock()
	if g.mrCreates != createsBefore {
		t.Fatalf("quick action sent POST /merge_requests: before=%d after=%d", createsBefore, g.mrCreates)
	}
	g.mu.Unlock()

	// 3. Reads: allow_failure still fails, stale-head omits next_step, reviewer states map cleanly.
	want(t, g.call(cfg, "status", `{"pull_request":1}`), `"conclusion":"failure"`)
	want(t, g.call(cfg, "publish_requirements", `{"pull_request":1}`), `"name":"ci"`)
	want(t, g.call(cfg, "workflow_status", `{"pull_request":1}`), `"next_step":"fix_checks"`)
	ci := g.call(cfg, "ci_status", `{"pull_request":1}`)
	want(t, ci, `"conclusion":"failure"`)
	if strings.Contains(ci, `"run":`) || strings.Contains(ci, `"excerpt":`) {
		t.Fatalf("unexpected run or excerpt in GitLab ci_status: %s", ci)
	}
	liveTip := g.branchSHA(h1)
	g.mu.Lock()
	g.staleMRSHA = "0000000000000000000000000000000000000001"
	g.mu.Unlock()
	staleWS := g.call(cfg, "workflow_status", `{"pull_request":1}`)
	want(t, staleWS, `"head":"`+liveTip+`"`, `"next_step_reason":"conflict_unknown"`)
	if strings.Contains(staleWS, `"next_step":`) {
		t.Fatalf("stale-head workflow_status must omit next_step: %s", staleWS)
	}
	g.mu.Lock()
	g.staleMRSHA, g.checkState, g.allowFailure, g.reviewerState = "", "success", false, "requested_changes"
	g.mu.Unlock()
	want(t, g.call(cfg, "workflow_status", `{"pull_request":1}`), `"next_step":"address_review"`)
	g.mu.Lock()
	g.reviewerState = "approved"
	g.mu.Unlock()
	want(t, g.call(cfg, "workflow_status", `{"pull_request":1}`), `"next_step":"ask_maintainer"`)
	g.mu.Lock()
	g.reviewerState = ""
	g.mu.Unlock()

	// 4. wait_event: refused without until; settles from checking+running to mergeable+success.
	want(t, g.call(cfg, "wait_event", `{"pull_request":1,"after":0,"timeout_ms":500}`), `"reason":"backend_unavailable"`)
	g.mu.Lock()
	g.mergeStatus, g.checkState, g.waitActive, g.waitPolls, g.flipStatus = "checking", "running", true, 0, false
	g.mu.Unlock()
	want(t, g.call(cfg, "wait_event", `{"pull_request":1,"after":0,"timeout_ms":2000,"until":"settled"}`), `"event":"settled"`)
	g.mu.Lock()
	if g.waitActive || g.waitPolls != 2 {
		t.Fatalf("wait_event did not traverse checking+running->mergeable+success: active=%t polls=%d", g.waitActive, g.waitPolls)
	}
	g.mu.Unlock()

	// 5. refresh + resolve across remote conflict on main.
	g.writeFile(filepath.Join(g.root, "seed", "a.txt"), "theirs\n", 0o600)
	g.git("-C", "seed", "add", "a.txt")
	g.git("-C", "seed", "commit", "--quiet", "-m", "conflict")
	g.git("-C", "seed", "push", "--quiet", g.bareDir, "main")
	want(t, g.call(cfg, "refresh", `{"handle":"`+h1+`"}`), `"outcome":"ok"`, `"state":"resolving"`, `"paths":["a.txt"]`)
	g.writeFile(filepath.Join(g.work, h1, "a.txt"), "resolved\n", 0o600)
	want(t, g.call(cfg, "resolve", `{"handle":"`+h1+`","step":"complete"}`), `"outcome":"ok"`, `"state":"updated"`)
	want(t, g.call(cfg, "refresh", `{"handle":"`+h1+`"}`), `"outcome":"ok"`, `"state":"current"`)

	// 6. hold + release_hold with ancestor-group label lookup and PUT add_labels/remove_labels.
	if ops := Workspace(cfgNoHold); slices.Contains(ops, contract.OpHold) || slices.Contains(ops, contract.OpReleaseHold) {
		t.Fatalf("hold exposed without hold_label: %v", ops)
	}
	head1 := g.branchSHA(h1)
	want(t, g.call(cfgNoHold, "hold", `{"handle":"`+h1+`","head":"`+head1+`"}`), `"reason":"backend_unavailable"`)
	placed := g.call(cfg, "hold", `{"handle":"`+h1+`","head":"`+head1+`","reason":"Wait."}`)
	want(t, placed, `"outcome":"ok"`)
	var holdResp struct{ Data contract.PlacedHold }
	if err := json.Unmarshal([]byte(placed), &holdResp); err != nil {
		t.Fatal(err)
	}
	want(t, g.call(cfg, "workflow_status", `{"pull_request":1}`), `"next_step":"release_hold"`)
	want(t, g.call(cfg, "release_hold", fmt.Sprintf(`{"handle":%q,"head":%q,"hold":%d}`, h1, head1, holdResp.Data.Hold)),
		`"outcome":"ok"`, `"remaining":"none"`)
	want(t, g.call(cfg, "workflow_status", `{"pull_request":1}`), `"next_step":"ask_maintainer"`)
	g.mu.Lock()
	if len(g.putPayloads) != 2 || g.putPayloads[0]["add_labels"] != "hold" || g.putPayloads[1]["remove_labels"] != "hold" {
		t.Fatalf("unexpected PUT payloads: %+v", g.putPayloads)
	}
	g.mu.Unlock()

	// 7. retire with delete_landed_branch: open refuses, dependent keeps, merged deletes.
	want(t, g.call(cfg, "retire", `{"handle":"`+h1+`"}`), `"reason":"pull_request_open"`)
	g.git("-C", g.bareDir, "update-ref", "refs/heads/main", head1)
	g.mu.Lock()
	g.pulls[0].state, g.dependentBase, g.pushAuth = "merged", h1, nil
	g.mu.Unlock()
	want(t, g.call(cfg, "retire", `{"handle":"`+h1+`"}`), `"outcome":"ok"`, `"kept":[]`)
	g.mu.Lock()
	if g.branchSHA(h1) != head1 || len(g.pushAuth) != 0 {
		t.Fatalf("dependent MR retire touched branch: sha=%s pushAuth=%q", g.branchSHA(h1), g.pushAuth)
	}
	g.mu.Unlock()
	h2, prev2 := g.prepareAndPreview(cfg, "second\n")
	want(t, g.publish(cfg, h2, prev2, "Add second", ""), `"outcome":"ok"`, `"pull_request":2`)
	head2 := g.branchSHA(h2)
	g.git("-C", g.bareDir, "update-ref", "refs/heads/main", head2)
	g.mu.Lock()
	g.pulls[1].state, g.dependentBase, g.pushAuth = "merged", "", nil
	g.mu.Unlock()
	want(t, g.call(cfg, "retire", `{"handle":"`+h2+`"}`), `"outcome":"ok"`)
	g.mu.Lock()
	if g.branchSHA(h2) != "" || !slices.Contains(g.pushAuth, "x-access-token:"+glWriteToken) {
		t.Fatalf("merged retire: sha=%s pushAuth=%q", g.branchSHA(h2), g.pushAuth)
	}
	g.mu.Unlock()
}
