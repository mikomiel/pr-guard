//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	wfReadToken  = "synthetic-read-token"
	wfWriteToken = "synthetic-write-token"
	wfCheckName  = "CI / test (pull_request)"
)

type wfPull struct {
	number       int
	title, body  string
	branch, head string
	closed       bool
}

type builtinWorkflowForge struct {
	t                    *testing.T
	root, workRoot, cfg  string
	serverURL            string
	mu                   sync.Mutex
	pulls                []wfPull
	pushes, createPulls  int
	loseCreateOnce       bool
	refuseListOnce       bool
	statuses             map[string][]string
	runCommit, jobStatus string
	runAttempt           int
	finishRerunAfterRead bool
	rerunSHA             string
	holdOn               bool
	events               []map[string]any
	comments             []string
}

func newBuiltinWorkflowForge(t *testing.T) *builtinWorkflowForge {
	t.Helper()
	root, repos, _ := bareRepository(t)
	f := &builtinWorkflowForge{t: t, root: root, workRoot: t.TempDir(), statuses: map[string][]string{}}
	f.git(filepath.Join(root, "owner/name.git"), "config", "http.receivepack", "true")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			f.api(w, r)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			f.mu.Lock()
			f.pushes++
			f.mu.Unlock()
		}
		repos.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	f.serverURL = server.URL
	readFile, writeFile, scanScript := filepath.Join(root, "read-token"), filepath.Join(root, "write-token"), filepath.Join(root, "scan")
	f.cfg = filepath.Join(root, "config.toml")
	f.writeFile(readFile, wfReadToken+"\n", 0o600)
	f.writeFile(writeFile, wfWriteToken+"\n", 0o600)
	f.writeFile(scanScript, "#!/bin/sh\nif grep -rq synthetic-secret commits files; then echo '{\"version\":1,\"result\":\"refused\",\"text\":\"x\"}'\nelse echo '{\"version\":1,\"result\":\"passed\"}'; fi\n", 0o700)
	cfgText := "version = 1\nprincipal = \"agent\"\nstate_dir = \"" + filepath.Join(root, "state") +
		"\"\nworkspace_dir = \"" + f.workRoot + "\"\n[forge]\nkind = \"forgejo\"\nurl = \"" + server.URL +
		"\"\ntoken = { file = \"" + readFile + "\" }\nwrite_token = { file = \"" + writeFile +
		"\" }\nhold_label = \"hold\"\n[[checks]]\nname = \"scan\"\ncommand = [\"" + scanScript +
		"\"]\n[[repositories]]\nalias = \"sample\"\nrepository = \"owner/name\"\nchecks = [\"scan\"]\nsecret_scan = \"scan\"\nrequired_checks = [\"" + wfCheckName + "\"]\n"
	f.writeFile(f.cfg, cfgText, 0o600)
	return f
}

func (f *builtinWorkflowForge) writeFile(path, content string, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *builtinWorkflowForge) readFile(path string) string {
	f.t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(raw)
}

func (f *builtinWorkflowForge) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.CommandContext(f.t.Context(), "git", append([]string{"-c", "user.name=Example", "-c", "user.email=example@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *builtinWorkflowForge) pushMain(files map[string]string, message string) string {
	f.t.Helper()
	seed := filepath.Join(f.root, "seed")
	for name, body := range files {
		f.writeFile(filepath.Join(seed, name), body, 0o600)
		f.git(seed, "add", name)
	}
	f.git(seed, "commit", "--quiet", "-m", message)
	tip := f.git(seed, "rev-parse", "HEAD")
	f.git(seed, "push", "--quiet", filepath.Join(f.root, "owner/name.git"), "main")
	return tip
}

func (f *builtinWorkflowForge) branchSHA(branch string) string {
	out, err := exec.Command("git", "-C", filepath.Join(f.root, "owner/name.git"), "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (f *builtinWorkflowForge) pullEntry(p wfPull) map[string]any {
	state, ref, head := "open", p.branch, f.branchSHA(p.branch)
	if p.closed {
		state, ref, head = "closed", "refs/pull/"+strconv.Itoa(p.number)+"/head", p.head
	} else if head == "" {
		head = p.head
	}
	repo := map[string]any{"full_name": "owner/name"}
	return map[string]any{"number": p.number, "title": p.title, "body": p.body, "state": state, "merged": false,
		"draft": false, "mergeable": true, "updated_at": "2026-01-01T00:00:00Z",
		"head": map[string]any{"label": p.branch, "ref": ref, "sha": head, "repo": repo},
		"base": map[string]any{"ref": "main", "repo": repo}}
}

func (f *builtinWorkflowForge) addEvent(kind, body string, labelID int) {
	row := map[string]any{"id": len(f.events) + 1, "type": kind, "body": body, "user": map[string]any{"id": 1}}
	if labelID > 0 {
		row["label"] = map[string]any{"id": labelID}
	}
	f.events = append(f.events, row)
}

func (f *builtinWorkflowForge) api(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	wantToken := "token " + wfReadToken
	if r.Method != http.MethodGet {
		wantToken = "token " + wfWriteToken
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/api/v1/repos/owner/name/")
	if !ok || r.Header.Get("Authorization") != wantToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	holdLabel := map[string]any{"id": 5, "name": "hold", "exclusive": false}
	list := func(rows any, n int) {
		w.Header().Set("X-Total-Count", strconv.Itoa(n))
		json.NewEncoder(w).Encode(rows)
	}
	switch {
	case r.Method == http.MethodPost && path == "pulls":
		var in map[string]string
		if json.NewDecoder(r.Body).Decode(&in) != nil || in["title"] == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.createPulls++
		p := wfPull{number: len(f.pulls) + 1, title: in["title"], body: in["body"], branch: in["head"], head: f.branchSHA(in["head"])}
		f.pulls = append(f.pulls, p)
		if f.loseCreateOnce {
			f.loseCreateOnce, f.refuseListOnce = false, true
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(f.pullEntry(p))
	case r.Method == http.MethodGet && path == "pulls":
		if r.URL.Query().Get("base") != "" {
			list([]any{}, 0)
			return
		}
		if f.refuseListOnce {
			f.refuseListOnce = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		head, rows := r.URL.Query().Get("head"), []map[string]any{}
		for _, p := range f.pulls {
			if head == "" || p.branch == head {
				rows = append(rows, f.pullEntry(p))
			}
		}
		list(rows, len(rows))
	case r.Method == http.MethodGet && path == "pulls/1" && len(f.pulls) >= 1:
		json.NewEncoder(w).Encode(f.pullEntry(f.pulls[0]))
	case r.Method == http.MethodGet && path == "git/refs/pull/1/head" && len(f.pulls) >= 1:
		head := f.pulls[0].head
		if !f.pulls[0].closed {
			if sha := f.branchSHA(f.pulls[0].branch); sha != "" {
				head = sha
			}
		}
		json.NewEncoder(w).Encode([]map[string]any{{"ref": "refs/pull/1/head", "object": map[string]any{"sha": head}}})
	case r.Method == http.MethodGet && path == "pulls/1/reviews":
		list([]any{}, 0)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "statuses/"):
		sha, rows := strings.TrimPrefix(path, "statuses/"), []map[string]any{}
		for i, st := range f.statuses[sha] {
			rows = append(rows, map[string]any{"id": i + 1, "context": wfCheckName, "status": st,
				"description": "", "target_url": "/owner/name/actions/runs/1/jobs/0", "creator": nil})
		}
		if f.finishRerunAfterRead && sha == f.rerunSHA {
			f.finishRerunAfterRead, f.jobStatus = false, "success"
			f.statuses[sha] = append(f.statuses[sha], "success")
		}
		list(rows, len(rows))
	case r.Method == http.MethodGet && path == "actions/runs":
		q, rows := r.URL.Query(), []map[string]any{}
		if f.runCommit != "" && (!q.Has("run_number") || q.Get("run_number") == "1") &&
			(!q.Has("workflow_id") || q.Get("workflow_id") == "ci.yml") &&
			(!q.Has("head_sha") || q.Get("head_sha") == f.runCommit) &&
			(!q.Has("ref") || q.Get("ref") == "refs/pull/1/head") {
			rows = append(rows, map[string]any{"id": 41, "index_in_repo": 1, "workflow_id": "ci.yml",
				"commit_sha": f.runCommit, "prettyref": "#1", "trigger_event": "pull_request",
				"event_payload": `{"action":"opened","pull_request":{"head":{"sha":"` + f.runCommit + `"}}}`})
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": len(rows), "workflow_runs": rows})
	case r.Method == http.MethodGet && path == "actions/runs/41/jobs":
		json.NewEncoder(w).Encode([]map[string]any{{"id": 101, "run_id": 41, "attempt": f.runAttempt, "name": "test", "task_id": 1, "status": f.jobStatus}})
	case r.Method == http.MethodGet && path == "actions/jobs/101/logs":
		io.WriteString(w, "synthetic test failure\n")
	case r.Method == http.MethodGet && path == "labels":
		list([]map[string]any{holdLabel}, 1)
	case r.Method == http.MethodGet && path == "issues/1/labels":
		labels := []map[string]any{}
		if f.holdOn {
			labels = append(labels, holdLabel)
		}
		json.NewEncoder(w).Encode(labels)
	case r.Method == http.MethodPost && path == "issues/1/labels":
		if !f.holdOn {
			f.holdOn = true
			f.addEvent("label", "1", 5)
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && path == "issues/1/labels/hold":
		if f.holdOn {
			f.holdOn = false
			f.addEvent("label", "", 5)
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "issues/1/timeline":
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if page < 1 || limit < 1 {
			list(f.events, len(f.events))
			break
		}
		from := (page - 1) * limit
		if from >= len(f.events) {
			list([]any{}, 0)
			break
		}
		slice := f.events[from:min(from+limit, len(f.events))]
		list(slice, len(slice))
	case r.Method == http.MethodPost && path == "issues/1/comments":
		var in map[string]string
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.comments = append(f.comments, in["body"])
		f.addEvent("comment", in["body"], 0)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": len(f.comments)})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "issues/comments/"):
		if n, err := strconv.Atoi(strings.TrimPrefix(path, "issues/comments/")); err != nil || n < 1 || n > len(f.comments) {
			w.WriteHeader(http.StatusNotFound)
		} else {
			json.NewEncoder(w).Encode(map[string]any{"id": n, "body": f.comments[n-1]})
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func decodeNumMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

func numInt(t *testing.T, v any) int64 {
	t.Helper()
	n, err := v.(json.Number).Int64()
	if err != nil {
		t.Fatalf("number %v: %v", v, err)
	}
	return n
}

func TestBuiltInWorkflow(t *testing.T) {
	f := newBuiltinWorkflowForge(t)
	program := filepath.Join(t.TempDir(), "pr-guard")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	noLeak := func(label, text string) {
		t.Helper()
		for _, secret := range []string{wfReadToken, wfWriteToken, f.root, f.serverURL} {
			if strings.Contains(text, secret) {
				t.Fatalf("%s leaked private text: %s", label, text)
			}
		}
	}
	if out, err := exec.CommandContext(ctx, program, "config", "check", "--config", f.cfg).CombinedOutput(); err != nil {
		t.Fatalf("config check: %v\n%s", err, out)
	} else {
		noLeak("config check", string(out))
	}
	mcpCmd := exec.CommandContext(ctx, program, "mcp", "--config", f.cfg)
	mcpCmd.Stderr = os.Stderr
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "workflow-test", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: mcpCmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	type m = map[string]any
	call := func(tool, wantOutcome string, args any) m {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil || res.Meta["io.github.mikomiel/pr-guard-outcome"] != wantOutcome {
			t.Fatalf("%s: got %+v, err=%v, want %s", tool, res, err, wantOutcome)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		content, _ := json.Marshal(res.Content)
		noLeak(tool, string(raw)+string(content))
		if wantOutcome == "refused" {
			return m{"reason": res.Meta["io.github.mikomiel/pr-guard-reason"]}
		}
		return decodeNumMap(t, raw)
	}
	lockEdit := func(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

	// 1. Prepare, edit, and preview.
	prep := call("prepare", "ok", m{"repository": "sample"})
	handle, dir, base := prep["handle"].(string), prep["path"].(string), prep["base"].(string)
	f.writeFile(filepath.Join(dir, "a.txt"), "ours\n", 0o600)
	f.writeFile(filepath.Join(dir, "keep.txt"), "mine\n", 0o600)
	preview := call("preview", "ok", m{"handle": handle})
	if preview["tip"] != "absent" || preview["snapshot"] == "" {
		t.Fatalf("preview: %v", preview)
	}

	// 2. Interrupted publish (lost create reply + unreadable list), then repeat: one commit, one push, one PR.
	lockEdit(func() { f.loseCreateOnce = true })
	pubArgs := m{"handle": handle, "base": base, "expected_tip": "absent", "snapshot": preview["snapshot"],
		"paths": []string{"a.txt", "keep.txt"}, "title": "Add files", "body": "Initial change"}
	call("publish", "uncertain", pubArgs)
	pub := call("publish", "ok", pubArgs)
	head1 := pub["commit"].(string)
	if numInt(t, pub["pull_request"]) != 1 || pub["remote_tip"] != head1 ||
		f.git(filepath.Join(f.root, "owner/name.git"), "rev-list", "--count", base+".."+head1) != "1" {
		t.Fatalf("publish: %v", pub)
	}
	lockEdit(func() {
		if f.pushes != 1 || f.createPulls != 1 || len(f.pulls) != 1 {
			t.Fatalf("pushes=%d createPulls=%d pulls=%d", f.pushes, f.createPulls, len(f.pulls))
		}
	})

	// 3. Failed check, CLI/MCP parity, fake-forge rerun, and wait_event.
	lockEdit(func() {
		f.runCommit, f.runAttempt, f.jobStatus, f.statuses[head1] = head1, 1, "failure", []string{"failure"}
	})
	ci := call("ci_status", "ok", m{"pull_request": 1})
	if c := ci["checks"].([]any)[0].(m); c["name"] != wfCheckName || c["conclusion"] != "failure" ||
		numInt(t, c["run"]) != 41 || numInt(t, c["attempt"]) != 1 || c["excerpt"] != "synthetic test failure" {
		t.Fatalf("ci_status check: %v", c)
	}
	cliCmd := exec.CommandContext(ctx, program, "read", "--config", f.cfg, "ci_status")
	cliCmd.Stdin = strings.NewReader(`{"pull_request":1}`)
	cliOut, err := cliCmd.Output()
	if err != nil {
		t.Fatalf("cli ci_status: %v", err)
	}
	noLeak("cli ci_status", string(cliOut))
	if cli := decodeNumMap(t, cliOut); cli["outcome"] != "ok" || !reflect.DeepEqual(cli["data"], ci) {
		t.Fatalf("CLI/MCP mismatch: cli=%v mcp=%v", cli, ci)
	}
	if st, ws := call("status", "ok", m{"pull_request": 1}), call("workflow_status", "ok", m{"pull_request": 1}); st["conclusion"] != "failure" || ws["state"] != "open" || ws["next_step"] != "fix_checks" {
		t.Fatalf("status=%v workflow_status=%v", st, ws)
	}
	ev1 := call("wait_event", "ok", m{"pull_request": 1, "after": 0, "timeout_ms": 5000})
	c1 := numInt(t, ev1["cursor"])
	if ev1["event"] != "ci_completed" || numInt(t, ev1["run"]) != 41 || numInt(t, ev1["attempt"]) != 1 || c1 <= 0 {
		t.Fatalf("wait_event 1: %v", ev1)
	}
	lockEdit(func() {
		f.runAttempt, f.jobStatus, f.finishRerunAfterRead, f.rerunSHA = 2, "running", true, head1
		f.statuses[head1] = append(f.statuses[head1], "pending")
	})
	ev2 := call("wait_event", "ok", m{"pull_request": 1, "after": c1, "timeout_ms": 200})
	c2 := numInt(t, ev2["cursor"])
	if ev2["event"] != "ci_completed" || numInt(t, ev2["run"]) != 41 || numInt(t, ev2["attempt"]) != 2 || c2 <= c1 {
		t.Fatalf("wait_event 2: %v", ev2)
	}
	if st, ev3 := call("status", "ok", m{"pull_request": 1}), call("wait_event", "ok", m{"pull_request": 1, "after": c2, "timeout_ms": 500, "until": "settled"}); st["conclusion"] != "success" || ev3["event"] != "settled" {
		t.Fatalf("status=%v settled=%v", st, ev3)
	}

	// 4. Conflict resolved after target moved (carry keep.txt, return a.txt).
	t1 := f.pushMain(map[string]string{"a.txt": "theirs 1\n", "keep.txt": "theirs keep\n"}, "target 1")
	if r1 := call("refresh", "ok", m{"handle": handle}); r1["state"] != "resolving" || r1["base"] != t1 || !slices.Equal(r1["paths"].([]any), []any{"a.txt", "keep.txt"}) {
		t.Fatalf("refresh 1: %v", r1)
	}
	f.writeFile(filepath.Join(dir, "a.txt"), "resolved a 1\n", 0o600)
	f.writeFile(filepath.Join(dir, "keep.txt"), "resolved keep\n", 0o600)
	t2 := f.pushMain(map[string]string{"a.txt": "theirs 2\n", "other.txt": "from target\n"}, "target 2")
	if stale := call("resolve", "refused", m{"handle": handle, "step": "complete"}); stale["reason"] != "stale_revision" {
		t.Fatalf("stale resolve: %v", stale)
	}
	if r2 := call("refresh", "ok", m{"handle": handle}); r2["state"] != "resolving" || r2["base"] != t2 || !slices.Equal(r2["paths"].([]any), []any{"a.txt", "keep.txt"}) || f.readFile(filepath.Join(dir, "keep.txt")) != "resolved keep\n" || !strings.Contains(f.readFile(filepath.Join(dir, "a.txt")), "theirs 2\n") {
		t.Fatalf("refresh 2: %v", r2)
	}
	f.writeFile(filepath.Join(dir, "a.txt"), "resolved a 2\n", 0o600)
	done := call("resolve", "ok", m{"handle": handle, "step": "complete"})
	head2 := done["head"].(string)
	if done["state"] != "updated" || done["base"] != t2 || f.branchSHA(handle) != head2 || f.git(dir, "show", "--no-patch", "--format=%P", head2) != head1+" "+t2 {
		t.Fatalf("resolve complete: %v", done)
	}
	for name, want := range map[string]string{"a.txt": "resolved a 2\n", "keep.txt": "resolved keep\n", "other.txt": "from target\n"} {
		if got := f.readFile(filepath.Join(dir, name)); got != want {
			t.Fatalf("%s=%q, want %q", name, got, want)
		}
	}

	// 5. Hold and release_hold.
	lockEdit(func() { f.statuses[head2] = []string{"success"} })
	holdID := numInt(t, call("hold", "ok", m{"handle": handle, "head": head2, "reason": "Checking workflow"})["hold"])
	lockEdit(func() {
		if !f.holdOn || len(f.comments) != 1 || !strings.Contains(f.comments[0], "Checking workflow") {
			t.Fatalf("hold state: on=%v comments=%q", f.holdOn, f.comments)
		}
	})
	if ws := call("workflow_status", "ok", m{"pull_request": 1}); ws["next_step"] != "release_hold" {
		t.Fatalf("workflow_status held: %v", ws)
	}
	rel := call("release_hold", "ok", m{"handle": handle, "head": head2, "hold": holdID})
	lockEdit(func() {
		if rel["remaining"] != "none" || f.holdOn {
			t.Fatalf("release_hold: %v on=%v", rel, f.holdOn)
		}
	})

	// 6. Retire with discard after PR closes.
	lockEdit(func() { f.pulls[0].closed, f.pulls[0].head = true, head2 })
	f.writeFile(filepath.Join(dir, "draft.txt"), "local work\n", 0o600)
	if ref := call("retire", "refused", m{"handle": handle}); ref["reason"] != "local_changes" {
		t.Fatalf("retire without discard: %v", ref)
	}
	snap2 := call("preview", "ok", m{"handle": handle})["snapshot"].(string)
	retired := call("retire", "ok", m{"handle": handle, "discard": snap2})
	var hasArchive, hasBranch bool
	for _, k := range retired["kept"].([]any) {
		switch k.(m)["kind"] {
		case "archive":
			hasArchive = true
		case "branch":
			hasBranch = true
		}
	}
	if !hasArchive || !hasBranch {
		t.Fatalf("retire kept: %v", retired["kept"])
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("workspace directory still exists: %v", err)
	}
	if lanes := call("lanes", "ok", m{})["lanes"].([]any); len(lanes) != 0 {
		t.Fatalf("lanes after retire: %v", lanes)
	}
}
