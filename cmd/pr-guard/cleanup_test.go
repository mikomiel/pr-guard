//go:build linux || darwin

package main

import (
	"bytes"
	"encoding/json"
	"errors"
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

func TestCleanupCLIPrune(t *testing.T) {
	f := newCleanupFixture(t)
	handle, wt := f.prepare()
	cloneDir, stateFile := filepath.Join(f.state, "clones", "sample.git"), filepath.Join(f.state, "clones", "sample.json")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	commit := func(name, body string) string {
		must(os.WriteFile(filepath.Join(wt, name), []byte(body), 0o600))
		f.git(wt, "add", name)
		f.git(wt, "commit", "--quiet", "-m", body)
		return f.git(wt, "rev-parse", "HEAD")
	}
	cat := func(id string) error { return exec.Command("git", "-C", cloneDir, "cat-file", "-e", id).Run() }
	backdate := func() {
		old := time.Now().Add(-72 * time.Hour)
		must(filepath.WalkDir(filepath.Join(cloneDir, "objects"), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			return os.Chtimes(p, old, old)
		}))
	}
	run := func(want int) cleanupReport {
		var out, diag bytes.Buffer
		if code := runCLI(t.Context(), []string{"cleanup", "--config", f.cfg}, nil, &out, &diag, nil); code != want {
			t.Fatalf("exit %d want %d: %s %s", code, want, out.String(), diag.String())
		}
		if all := out.String() + diag.String(); strings.Contains(all, "synthetic-cleanup-token") || strings.Contains(all, f.root) || strings.Contains(all, "127.0.0.1") {
			t.Fatalf("private leak: %s", all)
		}
		var rep cleanupReport
		must(json.Unmarshal(out.Bytes(), &rep))
		return rep
	}
	gBase, upstream := commit("g.txt", "g-base\n"), commit("c.txt", "upstream\n")
	f.git(wt, "reset", "--quiet", "--hard", gBase)
	base := commit("c.txt", "local\n")
	must(os.WriteFile(filepath.Join(wt, "g.txt"), []byte("dirty-autostash\n"), 0o600))
	_ = exec.Command("git", "-C", wt, "-c", "user.name=Example", "-c", "user.email=example@example.com", "rebase", "--autostash", upstream).Run()
	if _, err := os.Stat(filepath.Join(cloneDir, "worktrees", handle, "rebase-merge", "autostash")); err != nil {
		t.Fatalf("missing autostash: %v", err)
	}
	garbage := f.git(cloneDir, "commit-tree", f.git(cloneDir, "mktree"), "-m", "garbage")
	backdate()
	if rep := run(0); rep.Outcome != "ok" || len(rep.PrunedClones) != 0 || cat(garbage) != nil {
		t.Fatalf("expected rebase skip keeping garbage: %+v", rep)
	}
	f.git(wt, "rebase", "--abort")
	if got, err := os.ReadFile(filepath.Join(wt, "g.txt")); err != nil || string(got) != "dirty-autostash\n" {
		t.Fatalf("autostash lost: %q %v", got, err)
	}
	refreshed := commit("f.txt", "refreshed\n")
	f.git(wt, "reset", "--quiet", "--hard", base)
	origHead := commit("f.txt", "orig-head\n")
	f.git(wt, "reset", "--quiet", "--hard", base)
	f.git(wt, "reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all")
	f.git(wt, "update-ref", "ORIG_HEAD", origHead)
	recPath, initBase := filepath.Join(f.state, "workspaces", handle+".json"), f.git(cloneDir, "rev-parse", "refs/pr-guard/target/main")
	raw, err := os.ReadFile(recPath)
	oldKey := `"base":"` + initBase + `"`
	patched := bytes.Replace(raw, []byte(oldKey), []byte(oldKey+`,"refreshed":"`+refreshed+`"`), 1)
	if err != nil || bytes.Equal(raw, patched) {
		t.Fatalf("patch record: %v", err)
	}
	must(os.WriteFile(recPath, patched, 0o600))
	backdate()
	if rep := run(0); rep.Outcome != "ok" || !slices.Equal(rep.PrunedClones, []string{"sample"}) || cat(refreshed) != nil || cat(origHead) != nil || cat(garbage) == nil {
		t.Fatalf("prune check failed: %+v", rep)
	}
	must(errors.Join(os.Remove(stateFile), os.WriteFile(filepath.Join(cloneDir, "worktrees", handle, "ORIG_HEAD"), []byte("bad\n"), 0o600)))
	if rep := run(4); rep.Outcome != "uncertain" || len(rep.PrunedClones) != 0 {
		t.Fatalf("uncertain: %+v", rep)
	}
	if _, err := os.Lstat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("state written: %v", err)
	}
}
