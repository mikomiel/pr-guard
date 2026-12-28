//go:build unix

package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/store"
)

const passed = `echo '{"version":1,"result":"passed"}'`

// script writes the directory of the fixture into the script, because a check
// gets no variable of the test.
func script(text string) Check {
	text = "OUT='" + os.Getenv("OUT") + "'; " + text
	return Check{Name: "scan", Stage: "check", Args: []string{"/bin/sh", "-c", text}, Limit: time.Minute}
}

func (f *fixture) read(name string) string {
	f.t.Helper()
	text, err := os.ReadFile(filepath.Join(f.out, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(text)
}

func TestResults(t *testing.T) {
	f := newFixture(t)
	refused := func(text string) string {
		return `printf '%s' '{"version":1,"result":"refused","text":"` + text + `"}'`
	}
	long := strings.Repeat("é", maxText+1)
	for _, test := range []struct{ name, script, text, err string }{
		{name: "passed", script: passed},
		{name: "refused", script: refused(`two\n\tlines \u001b[31m\u0000`), text: "two lines [31m"},
		{name: "long text", script: refused(long), text: long[:len(long)-len("é")]},
		{name: "exit status", script: passed + "; exit 1", err: "exit status 1"},
		{name: "crash", script: passed + "; kill -KILL $$", err: "signal: killed"},
		{name: "time limit", script: "trap 'exit 0' TERM; " + passed + "; sleep 60 & wait", err: "deadline"},
		{name: "child keeps stdout", script: "sleep 60 & " + passed, err: "WaitDelay"},
		{name: "much output", script: passed + "; head -c 70000 /dev/zero | tr '\\0' ' '", err: "too much"},
		{name: "no answer", script: "true", err: "not valid"},
		{name: "text", script: "echo fine", err: "not valid"},
		{name: "two answers", script: passed + "; " + passed, err: "not valid"},
		{name: "version", script: `echo '{"version":2,"result":"passed"}'`, err: "not valid"},
		{name: "unknown result", script: `echo '{"version":1,"result":"ok"}'`, err: "not valid"},
		{name: "unknown field", script: `echo '{"version":1,"result":"passed","x":1}'`, err: "not valid"},
		{name: "repeated name", script: `echo '{"version":1,"result":"refused","result":"passed"}'`, err: "not valid"},
		{name: "other case", script: `echo '{"version":1,"Result":"passed"}'`, err: "not valid"},
		{name: "passed with text", script: `echo '{"version":1,"result":"passed","text":"no"}'`, err: "not valid"},
		{name: "refused without text", script: refused(" "), err: "not valid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := script(test.script)
			if test.name == "time limit" {
				c.Limit = 200 * time.Millisecond
			}
			res, err := f.Run(t.Context(), c, f.ids("base"))
			want := Result{Passed: test.text == "" && test.err == "", Text: test.text}
			if res != want || (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
				t.Errorf("res = %+v, err = %v", res, err)
			}
		})
	}
}

func TestSetupThatCannotRun(t *testing.T) {
	f := newFixture(t)
	ids, dir := f.ids("base"), f.Dir
	t.Chdir(filepath.Dir(dir)) // So that a relative directory would work.
	for name, change := range map[string]func(*Check){
		"no program":       func(c *Check) { c.Args = nil },
		"relative program": func(c *Check) { c.Args[0] = "sh" },
		"no time limit":    func(c *Check) { c.Limit = 0 },
		"relative Dir":     func(*Check) { f.Dir = "checks" },
	} {
		c := script(passed)
		f.Dir = dir
		change(&c)
		if res, err := f.Run(t.Context(), c, ids); res.Passed || err == nil || !strings.Contains(err.Error(), "it needs") {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
}

func TestEnvironmentAndErrors(t *testing.T) {
	f := newFixture(t)
	t.Setenv("LISTED", "synthetic-listed")
	t.Setenv("FORGE_TOKEN", "synthetic-token")
	stderr := &bytes.Buffer{}
	f.Stderr = stderr
	c := script(`env >"$OUT/env"; pwd >"$OUT/pwd"; echo synthetic-diagnostic >&2; echo synthetic-output; exit 1`)
	_, err := f.Run(t.Context(), c, f.ids("base"))
	if err == nil || strings.Contains(err.Error(), "synthetic") || stderr.String() != "synthetic-diagnostic\n" {
		t.Errorf("err = %v, stderr = %q", err, stderr)
	}
	env := f.read("env")
	if !strings.Contains(env, "GIT_NO_REPLACE_OBJECTS=1\n") ||
		strings.Contains(env, "synthetic") || strings.Contains(env, "HOME=") {
		t.Errorf("env = %q", env)
	}
	if dir := f.read("pwd"); !strings.HasPrefix(dir, f.Dir+"/run-") {
		t.Errorf("pwd = %q", dir)
	}
}

// A scan writes what it found. None of it gets out.
func TestScanWritesStayInside(t *testing.T) {
	f := newFixture(t)
	stderr := &bytes.Buffer{}
	f.Stderr = stderr
	c := script(`echo synthetic-diagnostic >&2; echo '{"version":1,"result":"refused","text":"synthetic-value"}'`)
	c.Scan = true
	res, err := f.Run(t.Context(), c, f.ids("base"))
	if err != nil || res != (Result{}) || stderr.Len() != 0 {
		t.Errorf("res = %+v, err = %v, stderr = %q", res, err, stderr)
	}
}

func TestTexts(t *testing.T) {
	f := newFixture(t)
	c := script(`cat >"$OUT/stdin"; cp -R . "$OUT/copy"; ` + passed)
	texts := []Text{{"title", "a title\x00"}, {"body", "one\ntwo"}}
	if res, err := f.Texts(t.Context(), c, texts); err != nil || !res.Passed {
		t.Fatal(res, err)
	}
	var req request
	if err := json.Unmarshal([]byte(f.read("stdin")), &req); err != nil {
		t.Fatal(err)
	}
	want := []text{{"title", "files/title"}, {"body", "files/body"}}
	if req.Commits == nil || len(req.Commits) != 0 || !slices.Equal(req.Texts, want) ||
		f.read("copy/files/title") != "a title\x00" || f.read("copy/files/body") != "one\ntwo" {
		t.Errorf("%+v", req)
	}
	for name, texts := range map[string][]Text{
		"none":       nil,
		"a path":     {{"../x", "a"}},
		"other name": {{"notes", "a"}},
		"repeated":   {{"title", "a"}, {"title", "b"}},
	} {
		if res, err := f.Texts(t.Context(), script(passed), texts); err == nil || res.Passed {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
}

// Files that are in no commit are the changes of one that is none.
func TestFiles(t *testing.T) {
	f := newFixture(t)
	c := script(`cat >"$OUT/stdin"; cp -R . "$OUT/copy"; ` + passed)
	files := []File{{"d/a", "100644", []byte("one\x00")}, {"l", "120000", []byte("target")}, {"b", "100755", []byte("one\x00")}}
	if res, err := f.Files(t.Context(), c, files); err != nil || !res.Passed {
		t.Fatal(res, err)
	}
	var req request
	if err := json.Unmarshal([]byte(f.read("stdin")), &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Commits) != 1 || req.Commits[0].ID != strings.Repeat("0", 40) || len(req.Commits[0].Changes) != 3 ||
		f.read("copy/"+req.Commits[0].File) != "" {
		t.Fatalf("%+v", req)
	}
	for i, got := range req.Commits[0].Changes {
		if got.Path != files[i].Path || got.Mode != files[i].Mode || f.read("copy/"+got.File) != string(files[i].Content) ||
			got.File != "files/"+got.ID {
			t.Errorf("%+v", got)
		}
	}
	defer func(changes, bytes int) { maxChanges, maxBytes = changes, bytes }(maxChanges, maxBytes)
	maxChanges, maxBytes = 2, 14
	for name, files := range map[string][]File{
		"none":     nil,
		"too many": files,
		"too much": {{"a", "100644", []byte("0123456789abcde")}},
		"a name":   {{"\xff", "100644", nil}},
	} {
		if res, err := f.Files(t.Context(), script(passed), files); err == nil || res.Passed {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
}

// TestBackend is pr-guard in TestCheckHoldsTheLock. It does nothing by itself.
func TestBackend(t *testing.T) {
	dir := os.Getenv("HOOK_BACKEND")
	if dir == "" {
		t.Skip("a helper of another test")
	}
	records, err := store.Open(dir, "things")
	if err != nil {
		t.Fatal(err)
	}
	l, err := records.Lock("one")
	if err != nil {
		t.Fatal(err)
	}
	r := Runner{Repo: dir, Dir: filepath.Join(dir, "checks"), Keep: l.File()}
	c := Check{Name: "slow", Args: []string{"/bin/sh", "-c",
		`echo $$ >"$0/new"; mv "$0/new" "$0/pid"; sleep 60`, dir}, Limit: time.Minute}
	r.Texts(context.Background(), c, []Text{{"title", "a"}})
}

func TestCheckHoldsTheLock(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := exec.Command(os.Args[0], "-test.run=^TestBackend$")
	backend.Env = append(os.Environ(), "HOOK_BACKEND="+dir)
	if err := backend.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { backend.Process.Kill(); backend.Wait() }()
	var pid int
	waitFor(t, func() bool {
		text, _ := os.ReadFile(filepath.Join(dir, "pid"))
		pid, err = strconv.Atoi(strings.TrimSpace(string(text)))
		return err == nil
	})
	group := -pid // The check leads its own group.
	defer syscall.Kill(group, syscall.SIGKILL)
	backend.Process.Kill()
	backend.Wait()
	records, err := store.Open(dir, "things")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	if _, err := records.Lock("one"); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("while the check lives: %v", err)
	}
	syscall.Kill(group, syscall.SIGKILL)
	waitFor(t, func() bool {
		l, err := records.Lock("one")
		if err == nil {
			l.Close()
		}
		return err == nil
	})
}

func TestStopEndsTheGroup(t *testing.T) {
	for _, test := range []struct {
		name, script string
		cancel       bool
	}{
		{name: "canceled", cancel: true,
			script: `trap '' TERM; sleep 60 & echo $$ $! >"$OUT/new"; mv "$OUT/new" "$OUT/pids"; wait`},
		{name: "left after the end", script: `sleep 60 >/dev/null 2>&1 & echo $! >"$OUT/pids"; ` + passed},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ids, done := f.ids("base"), make(chan error, 1)
			go func() {
				_, err := f.Run(ctx, script(test.script), ids)
				done <- err
			}()
			if test.cancel {
				waitFor(t, func() bool { _, err := os.Stat(filepath.Join(f.out, "pids")); return err == nil })
				cancel()
			}
			if err := <-done; errors.Is(err, context.Canceled) != test.cancel || !test.cancel && err != nil {
				t.Error(err)
			}
			for _, field := range strings.Fields(f.read("pids")) {
				pid, err := strconv.Atoi(field)
				if err != nil {
					t.Fatal(err)
				}
				// The sleep is longer than this wait.
				waitFor(t, func() bool { return syscall.Kill(pid, 0) != nil })
			}
		})
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timeout")
		}
	}
}

func TestCommandGetsTheCommits(t *testing.T) {
	f := newFixture(t)
	ids := f.ids("add")
	res, err := f.Run(t.Context(), script(`cat >"$OUT/stdin"; cp -R . "$OUT/copy"; `+passed), ids)
	if err != nil || !res.Passed {
		t.Fatal(res, err)
	}
	var req request
	if err := json.Unmarshal([]byte(f.read("stdin")), &req); err != nil {
		t.Fatal(err)
	}
	if req.Version != 1 || req.Check != "scan" || req.Stage != "check" || req.Repository != f.Repo || len(req.Commits) != 1 {
		t.Fatalf("%+v", req)
	}
	if file := req.Commits[0].Changes[1]; file.Path != "A.txt" || f.read("copy/"+file.File) != "one\r\x00" {
		t.Errorf("%+v", file)
	}
}

// files returns every file below dir with its content.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	all := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		all[path] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// A refusal writes nothing in the clone, and no run leaves a directory, also not
// one of a killed run. Another run that is active keeps them.
func TestNothingStays(t *testing.T) {
	f := newFixture(t)
	left := filepath.Join(f.Dir, "run-left", "files")
	if err := errors.Join(os.MkdirAll(left, 0700), os.WriteFile(filepath.Join(left, "x"), nil, 0400),
		os.Chmod(left, 0500)); err != nil {
		t.Fatal(err)
	}
	checksRoot, err := store.OpenRoot(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer checksRoot.Close()
	unlock, err := lock(checksRoot, func() {}) // Another run.
	if err != nil {
		t.Fatal(err)
	}
	before, ids := files(t, f.Repo), f.ids("add")
	c := script(`mkdir -p x/y; chmod 500 x; echo '{"version":1,"result":"refused","text":"no"}'`)
	if res, err := f.Run(t.Context(), c, ids); err != nil || res.Passed {
		t.Fatal(res, err)
	}
	if !maps.Equal(before, files(t, f.Repo)) {
		t.Error("the clone changed")
	}
	if names, _ := filepath.Glob(f.Dir + "/*"); !slices.Equal(names, []string{filepath.Dir(left)}) {
		t.Errorf("with another run: %v", names)
	}
	unlock()
	if _, err := f.Run(t.Context(), c, ids); err != nil {
		t.Fatal(err)
	}
	if names, _ := filepath.Glob(f.Dir + "/*"); names != nil {
		t.Errorf("after it: %v", names)
	}
}
