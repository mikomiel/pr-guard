//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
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

	"github.com/mikomiel/pr-guard/internal/workspace"
)

type cleanupFixture struct {
	t                      *testing.T
	root, state, work, cfg string
	mu                     sync.Mutex
	pulls                  map[string]string // branch -> raw JSON reply body
	total                  map[string]string // branch -> X-Total-Count override
	status                 map[string]int    // branch -> HTTP status override
}

func newCleanupFixture(t *testing.T) *cleanupFixture {
	t.Helper()
	root, repositories, _ := bareRepository(t)
	f := &cleanupFixture{
		t:      t,
		root:   root,
		state:  filepath.Join(root, "state"),
		work:   filepath.Join(root, "work"),
		pulls:  map[string]string{},
		total:  map[string]string{},
		status: map[string]int{},
	}
	const token = "synthetic-cleanup-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "token "+token {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.URL.Path != "/api/v1/repos/owner/name/pulls" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			branch := r.URL.Query().Get("head")
			f.mu.Lock()
			code := f.status[branch]
			body := f.pulls[branch]
			total := f.total[branch]
			f.mu.Unlock()
			if code != 0 {
				w.WriteHeader(code)
				return
			}
			if body == "" {
				body = "[]"
			}
			if total == "" {
				if body == "[]" {
					total = "0"
				} else {
					total = "1"
				}
			}
			w.Header().Set("X-Total-Count", total)
			io.WriteString(w, body)
			return
		}
		repositories.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.cfg = filepath.Join(dir, "config.toml")
	configText := "version = 1\nprincipal = \"agent\"\nstate_dir = \"" + f.state +
		"\"\nworkspace_dir = \"" + f.work + "\"\n" +
		"[forge]\nkind = \"forgejo\"\nurl = \"" + server.URL + "\"\ntoken = { file = \"" + tokenFile + "\" }\n" +
		"[[repositories]]\nalias = \"sample\"\nrepository = \"owner/name\"\n"
	if err := os.WriteFile(f.cfg, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *cleanupFixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.CommandContext(f.t.Context(), "git", append([]string{"-c", "user.name=Example", "-c", "user.email=example@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *cleanupFixture) prepare() (string, string) {
	f.t.Helper()
	var out, diag bytes.Buffer
	cmd := exec.CommandContext(f.t.Context(), os.Args[0], "backend", "--config", f.cfg)
	cmd.Stdin = strings.NewReader(`{"version":1,"session":"agent-session","operation":"prepare","arguments":{"repository":"sample"}}`)
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Run(); err != nil {
		f.t.Fatalf("prepare: %v stderr=%s stdout=%s", err, diag.String(), out.String())
	}
	var reply struct {
		Outcome string `json:"outcome"`
		Data    struct {
			Handle string `json:"handle"`
			Path   string `json:"path"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &reply); err != nil || reply.Outcome != "ok" {
		f.t.Fatalf("prepare reply: %s err=%v", out.String(), err)
	}
	return reply.Data.Handle, reply.Data.Path
}

func (f *cleanupFixture) release() {
	f.t.Helper()
	cmd := exec.CommandContext(f.t.Context(), os.Args[0], "backend", "--config", f.cfg)
	cmd.Stdin = strings.NewReader(`{"version":1,"session":"agent-session","operation":"release","arguments":{}}`)
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("release: %v %s", err, out)
	}
}

func (f *cleanupFixture) land(dir, name string) string {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.git(dir, "add", name)
	f.git(dir, "commit", "--quiet", "-m", name)
	commit := f.git(dir, "rev-parse", "HEAD")
	seed := filepath.Join(f.root, "seed")
	f.git(seed, "fetch", "--quiet", dir, commit)
	f.git(seed, "merge", "--quiet", "--no-ff", "-m", "merge "+name, "FETCH_HEAD")
	f.git(seed, "push", "--quiet", filepath.Join(f.root, "owner/name.git"), "main")
	return commit
}

func (f *cleanupFixture) setOpenPull(handle, commit string, number int) {
	f.t.Helper()
	branch := workspace.Branch(handle)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls[branch] = `[{"number":` + strconv.Itoa(number) +
		`,"title":"PR","body":"","state":"open","merged":false,"draft":false,` +
		`"head":{"label":"` + branch + `","ref":"` + branch + `","sha":"` + commit + `","repo":{"full_name":"owner/name"}},` +
		`"base":{"ref":"main","repo":{"full_name":"owner/name"}}}]`
	f.total[branch] = "1"
}

func TestCleanupCLI(t *testing.T) {
	f := newCleanupFixture(t)

	landed, landedDir := f.prepare()
	f.land(landedDir, "landed.txt")

	openPR, openPRDir := f.prepare()
	openCommit := f.land(openPRDir, "open.txt")
	f.setOpenPull(openPR, openCommit, 12)

	fresh, _ := f.prepare()
	f.release()

	live, liveDir := f.prepare()
	f.land(liveDir, "live.txt")

	var out, diag bytes.Buffer
	code := runCLI(t.Context(), []string{"cleanup", "--config", f.cfg}, nil, &out, &diag, nil)
	if code != 0 || diag.Len() != 0 {
		t.Fatalf("exit %d, stdout=%s stderr=%s", code, out.String(), diag.String())
	}
	if all := out.String() + diag.String(); strings.Contains(all, "synthetic-cleanup-token") ||
		strings.Contains(all, f.root) || strings.Contains(all, "127.0.0.1") {
		t.Fatalf("private text leaked: %s", all)
	}
	var report cleanupReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("bad JSON %s: %v", out.String(), err)
	}
	if report.Outcome != "ok" || len(report.Removed) != 1 || report.Removed[0].Handle != landed {
		t.Fatalf("unexpected report: %+v", report)
	}
	wantReasons := map[string]string{
		openPR: workspace.ErrPullOpen.Error(),
		fresh:  workspace.ErrNoOwnCommits.Error(),
		live:   "live lease",
	}
	for handle, want := range wantReasons {
		idx := slices.IndexFunc(report.Kept, func(k workspace.Kept) bool { return k.Handle == handle })
		if idx < 0 || report.Kept[idx].Failed || !strings.Contains(report.Kept[idx].Reason, want) {
			t.Errorf("%s: kept=%+v want %q", handle, report.Kept, want)
		}
	}
}

func TestCleanupCLIPartialFailure(t *testing.T) {
	f := newCleanupFixture(t)

	good, goodDir := f.prepare()
	f.land(goodDir, "good.txt")

	incomplete, incompleteDir := f.prepare()
	f.land(incompleteDir, "incomplete.txt")
	branch := workspace.Branch(incomplete)
	f.mu.Lock()
	f.pulls[branch] = "[]"
	f.total[branch] = "5" // Incomplete PR list: X-Total-Count disagrees.
	f.mu.Unlock()
	f.release()

	var out, diag bytes.Buffer
	code := runCLI(t.Context(), []string{"cleanup", "--config", f.cfg}, nil, &out, &diag, nil)
	if code != 4 {
		t.Fatalf("exit %d, stdout=%s stderr=%s", code, out.String(), diag.String())
	}
	if all := out.String() + diag.String(); strings.Contains(all, "synthetic-cleanup-token") ||
		strings.Contains(all, f.root) || strings.Contains(all, "127.0.0.1") {
		t.Fatalf("private text leaked: %s", all)
	}
	var report cleanupReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("bad JSON %s: %v", out.String(), err)
	}
	if report.Outcome != "uncertain" || len(report.Removed) != 1 || report.Removed[0].Handle != good {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(report.Kept) != 1 || report.Kept[0].Handle != incomplete || !report.Kept[0].Failed ||
		!strings.Contains(report.Kept[0].Reason, "cannot read pull requests") {
		t.Fatalf("unexpected kept: %+v", report.Kept)
	}
}

func TestCleanupCLIArgumentsAndNotTool(t *testing.T) {
	f := newCleanupFixture(t)
	for _, args := range [][]string{
		{"cleanup"},
		{"cleanup", "--config", f.cfg, "--force"},
		{"cleanup", "--config", f.cfg, "--discard"},
		{"cleanup", "--config", "relative.toml"},
		{"cleanup", "--backend", f.cfg},
	} {
		var out, diag bytes.Buffer
		if code := runCLI(t.Context(), args, nil, &out, &diag, nil); code != 2 {
			t.Errorf("%v: exit %d, stdout=%s stderr=%s", args, code, out.String(), diag.String())
		}
	}
	for _, args := range [][]string{{"cleanup", "--help"}, {"cleanup", "-h"}} {
		var out, diag bytes.Buffer
		if code := runCLI(t.Context(), args, nil, &out, &diag, nil); code != 0 || out.String() != usage || diag.Len() != 0 {
			t.Errorf("%v: exit %d, stderr=%q", args, code, diag.String())
		}
	}

	dir := t.TempDir()
	githubCfg := filepath.Join(dir, "github.toml")
	missingKeysCfg := filepath.Join(dir, "missing.toml")
	if err := os.WriteFile(githubCfg, []byte("version = 1\nprincipal = \"agent\"\nstate_dir = \""+filepath.Join(dir, "s")+
		"\"\nworkspace_dir = \""+filepath.Join(dir, "w")+"\"\n[forge]\nkind = \"github\"\nurl = \"https://github.com\"\ntoken = { file = \""+
		filepath.Join(dir, "tok")+"\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(missingKeysCfg, []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []string{filepath.Join(dir, "absent.toml"), githubCfg, missingKeysCfg} {
		var out, diag bytes.Buffer
		if code := runCLI(t.Context(), []string{"cleanup", "--config", cfg}, nil, &out, &diag, nil); code != 3 {
			t.Errorf("%s: exit %d, stdout=%s stderr=%s", cfg, code, out.String(), diag.String())
		}
	}

	var out, diag bytes.Buffer
	if code := runCLI(t.Context(), []string{"tools", "--config", f.cfg}, nil, &out, &diag, nil); code != 0 {
		t.Fatalf("tools: exit %d, stderr=%s", code, diag.String())
	}
	if strings.Contains(out.String(), `"cleanup"`) {
		t.Fatalf("cleanup must not be offered as an MCP tool: %s", out.String())
	}
}

func TestCleanupAndRunPerRepositoryWorkspaceDir(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withDefault bool
	}{
		{"override-only", false},
		{"mixed-root", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCleanupFixture(t)
			raw, err := os.ReadFile(f.cfg)
			if err != nil {
				t.Fatal(err)
			}
			overrideWork := filepath.Join(f.root, "override-work")
			text := string(raw)
			if !tc.withDefault {
				text = strings.Replace(text, "workspace_dir = \""+f.work+"\"\n", "", 1)
			}
			text += "workspace_dir = \"" + overrideWork + "\"\n"
			if err := os.WriteFile(f.cfg, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}

			handle, dir := f.prepare()
			wantDir := filepath.Join(overrideWork, handle)
			if dir != wantDir {
				t.Fatalf("prepare path=%q, want %q", dir, wantDir)
			}
			if tc.withDefault {
				if _, err := os.Lstat(filepath.Join(f.work, handle)); !os.IsNotExist(err) {
					t.Fatalf("default work dir unexpectedly contains %s: %v", handle, err)
				}
			}

			pwd, err := exec.LookPath("pwd")
			if err != nil {
				t.Fatal(err)
			}
			outFile := filepath.Join(t.TempDir(), "out")
			outF, err := os.Create(outFile)
			if err != nil {
				t.Fatal(err)
			}
			errFile := filepath.Join(t.TempDir(), "err")
			errF, err := os.Create(errFile)
			if err != nil {
				outF.Close()
				t.Fatal(err)
			}
			code := runLocked([]string{"--config", f.cfg, handle, pwd}, nil, outF, errF)
			outF.Close()
			errF.Close()
			outBytes, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatal(err)
			}
			errBytes, _ := os.ReadFile(errFile)
			if code != 0 || strings.TrimSpace(string(outBytes)) != wantDir {
				t.Fatalf("runLocked exit=%d stdout=%q stderr=%q want=%q", code, string(outBytes), string(errBytes), wantDir)
			}

			f.land(dir, "landed.txt")
			f.release()

			var out, diag bytes.Buffer
			code = runCLI(t.Context(), []string{"cleanup", "--config", f.cfg}, nil, &out, &diag, nil)
			if code != 0 || diag.Len() != 0 {
				t.Fatalf("cleanup exit %d, stdout=%s stderr=%s", code, out.String(), diag.String())
			}
			var report cleanupReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatalf("bad JSON %s: %v", out.String(), err)
			}
			if report.Outcome != "ok" || len(report.Removed) != 1 || report.Removed[0].Handle != handle {
				t.Fatalf("unexpected report: %+v", report)
			}
			if _, err := os.Lstat(wantDir); !os.IsNotExist(err) {
				t.Fatalf("workspace not removed %s: %v", wantDir, err)
			}
		})
	}
}

func TestCleanupCLIPrunesCloneOncePerInterval(t *testing.T) {
	f := newCleanupFixture(t)
	_, _ = f.prepare()
	f.release()

	var out, diag bytes.Buffer
	code := runCLI(t.Context(), []string{"cleanup", "--config", f.cfg}, nil, &out, &diag, nil)
	if code != 0 || diag.Len() != 0 {
		t.Fatalf("first cleanup exit %d, stdout=%s stderr=%s", code, out.String(), diag.String())
	}
	if all := out.String() + diag.String(); strings.Contains(all, "synthetic-cleanup-token") ||
		strings.Contains(all, f.root) || strings.Contains(all, "127.0.0.1") {
		t.Fatalf("private text leaked: %s", all)
	}
	var report cleanupReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("bad JSON %s: %v", out.String(), err)
	}
	if report.Outcome != "ok" || !slices.Equal(report.PrunedClones, []string{"sample"}) {
		t.Fatalf("unexpected first report: %+v", report)
	}

	out.Reset()
	diag.Reset()
	code = runCLI(t.Context(), []string{"cleanup", "--config", f.cfg}, nil, &out, &diag, nil)
	if code != 0 || diag.Len() != 0 {
		t.Fatalf("second cleanup exit %d, stdout=%s stderr=%s", code, out.String(), diag.String())
	}
	report = cleanupReport{}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("bad JSON %s: %v", out.String(), err)
	}
	if report.Outcome != "ok" || len(report.PrunedClones) != 0 {
		t.Fatalf("unexpected second report: %+v", report)
	}

	// Tamper clone config and clear prune state so the next cleanup attempts pruning and fails cleanly.
	f.git(filepath.Join(f.state, "clones", "sample.git"), "config", "core.fsmonitor", "true")
	if err := os.Remove(filepath.Join(f.state, "clones", "sample.json")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	diag.Reset()
	code = runCLI(t.Context(), []string{"cleanup", "--config", f.cfg}, nil, &out, &diag, nil)
	if code != 4 {
		t.Fatalf("tampered cleanup exit %d, stdout=%s stderr=%s", code, out.String(), diag.String())
	}
	if all := out.String() + diag.String(); strings.Contains(all, "synthetic-cleanup-token") ||
		strings.Contains(all, f.root) || strings.Contains(all, "127.0.0.1") {
		t.Fatalf("private text leaked on failure: %s", all)
	}
	report = cleanupReport{}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("bad JSON %s: %v", out.String(), err)
	}
	if report.Outcome != "uncertain" || len(report.PrunedClones) != 0 {
		t.Fatalf("unexpected tampered report: %+v", report)
	}
}

func TestCleanupCLIPreservesRecordedAndPseudorefCommitsAcrossPrune(t *testing.T) {
	f := newCleanupFixture(t)

	recorded, recDir := f.prepare()
	f.land(recDir, "rec.txt")
	if err := os.WriteFile(filepath.Join(recDir, "rec-extra.txt"), []byte("rec\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(recDir, "add", "rec-extra.txt")
	f.git(recDir, "commit", "--quiet", "-m", "rec-extra")
	recCommit := f.git(recDir, "rev-parse", "HEAD")
	f.git(recDir, "reset", "--quiet", "--hard", "HEAD^")
	f.git(recDir, "reflog", "expire", "--expire=now", "--all")
	f.git(recDir, "update-ref", "-d", "ORIG_HEAD")

	recPath := filepath.Join(f.state, "workspaces", recorded+".json")
	rawRec, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]any
	if err := json.Unmarshal(rawRec, &env); err != nil {
		t.Fatal(err)
	}
	env["data"].(map[string]any)["refreshed"] = recCommit
	updatedRec, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recPath, updatedRec, 0o600); err != nil {
		t.Fatal(err)
	}

	origHandle, origDir := f.prepare()
	f.land(origDir, "orig.txt")
	if err := os.WriteFile(filepath.Join(origDir, "orig-extra.txt"), []byte("orig\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(origDir, "add", "orig-extra.txt")
	f.git(origDir, "commit", "--quiet", "-m", "orig-extra")
	origCommit := f.git(origDir, "rev-parse", "HEAD")
	f.git(origDir, "reset", "--quiet", "--hard", "HEAD^")
	f.git(origDir, "reflog", "expire", "--expire=now", "--all")

	f.release()

	cloneDir := filepath.Join(f.state, "clones", "sample.git")
	f.git(cloneDir, "repack", "-a", "-d", "-k", "-q")
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := filepath.WalkDir(filepath.Join(cloneDir, "objects"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, oldTime, oldTime)
	}); err != nil {
		t.Fatal(err)
	}

	for run := 1; run <= 2; run++ {
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{"cleanup", "--config", f.cfg}, nil, &out, &diag, nil)
		if code != 0 || diag.Len() != 0 {
			t.Fatalf("run %d exit %d, stdout=%s stderr=%s", run, code, out.String(), diag.String())
		}
		var report cleanupReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("run %d bad JSON %s: %v", run, out.String(), err)
		}
		if report.Outcome != "ok" || len(report.Removed) != 0 {
			t.Fatalf("run %d unexpected report: %+v", run, report)
		}
		if run == 1 && !slices.Equal(report.PrunedClones, []string{"sample"}) {
			t.Fatalf("run 1 expected pruned_clones=[sample], got %+v", report.PrunedClones)
		}
		for _, h := range []string{recorded, origHandle} {
			idx := slices.IndexFunc(report.Kept, func(k workspace.Kept) bool { return k.Handle == h })
			if idx < 0 || report.Kept[idx].Failed || !strings.Contains(report.Kept[idx].Reason, "exists only in") {
				t.Errorf("run %d %s: kept=%+v", run, h, report.Kept)
			}
		}
		if run == 1 {
			for label, oid := range map[string]string{"recorded": recCommit, "ORIG_HEAD": origCommit} {
				if err := exec.CommandContext(t.Context(), "git", "-C", cloneDir, "cat-file", "-e", oid).Run(); err != nil {
					t.Errorf("%s commit %s was pruned: %v", label, oid, err)
				}
			}
		}
	}
}
