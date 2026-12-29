//go:build unix

package gitcmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func (f *fixture) run(repo Repo, args ...string) (string, error) {
	out, err := f.runner.Run(f.t.Context(), Command{Repo: repo, Args: args})
	return string(out), err
}

// server returns the URL of a server that counts and refuses every request.
func server(t *testing.T) (string, *atomic.Int32) {
	count := new(atomic.Int32)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(s.Close)
	return s.URL, count
}

// Each vector first works with plain Git, so the refusal is what stops it. In a
// vector, $S is the script, $F the forge and $O the other server. Nothing may
// reach that one.
func TestCloneConfigurationRefused(t *testing.T) {
	for _, test := range []struct {
		name   string
		bare   bool     // Run in the clone. Else run in the workspace, with a changed file.
		config []string // Keys and values of the clone.
		file   string   // Below the root of the fixture.
		text   string
		args   string
		setup  func(f *fixture)
	}{
		{name: "hooks path", bare: true, config: []string{"core.hooksPath", "$R/hooks"},
			file: "hooks/reference-transaction", text: "#!/bin/sh\n$S\n", args: "update-ref refs/heads/new HEAD"},
		{name: "fsmonitor", config: []string{"core.fsmonitor", "$S"}, args: "status"},
		{name: "credential helper", bare: true, config: []string{"credential.helper", "!$S </dev/null"}, args: "ls-remote $F"},
		{name: "SSH command", bare: true, config: []string{"core.sshCommand", "$S </dev/null;false"},
			args: "ls-remote ssh://127.0.0.1/repo.git"},
		{name: "URL rewriting", bare: true, config: []string{"url.$O/.insteadOf", "$F"}, args: "ls-remote $F"},
		{name: "remote named like the URL", bare: true, config: []string{"remote.$F.url", "$O/repo.git"}, args: "ls-remote $F"},
		{name: "URL of origin", bare: true, config: []string{"remote.origin.url", "$O/repo.git"}, args: "ls-remote origin"},
		{name: "remotes directory", bare: true, file: "clone.git/remotes/origin", text: "URL: $O/repo.git\n",
			args: "ls-remote origin"},
		{name: "branches directory", bare: true, file: "clone.git/branches/origin", text: "$O/repo.git\n",
			args: "ls-remote origin"},
		{name: "proxy", bare: true, config: []string{"http.proxy", "$O"}, args: "ls-remote http://forge.invalid/repo.git"},
		{name: "filter", config: []string{"filter.x.clean", "$S"}, file: "work/.gitattributes", text: "* filter=x\n",
			args: "status"},
		{name: "external diff", config: []string{"diff.external", "$S"}, args: "diff"},
		{name: "textconv", config: []string{"diff.x.textconv", "$S"}, file: "work/.gitattributes", text: "note diff=x\n",
			args: "diff"},
		{name: "signing", config: []string{"commit.gpgSign", "true", "gpg.program", "$S"}, args: "commit-tree -S -m x main^{tree}"},
		{name: "merge driver", bare: true, config: []string{"merge.x.driver", "$S", "merge.default", "x"},
			args: "merge-tree --write-tree ours theirs", setup: func(f *fixture) {
				work := f.work.WorkTree
				for _, side := range []string{"ours", "theirs"} {
					f.git(work, "checkout", "--quiet", "--detach", "main")
					f.write(filepath.Join(work, "note"), side)
					f.git(work, "commit", "--quiet", "--all", "-m", side)
					f.git(work, "branch", side)
				}
			}},
		{name: "include", config: []string{"include.path", "$R/included"}, file: "included",
			text: "[core]\nfsmonitor = $S\n", args: "status"},
		{name: "worktree configuration", config: []string{"extensions.worktreeConfig", "true"}, args: "status",
			setup: func(f *fixture) {
				// Git asks for core.bare when a bare clone uses worktree configuration.
				f.git(f.work.WorkTree, "config", "--worktree", "core.bare", "false")
				f.git(f.work.WorkTree, "config", "--worktree", "core.fsmonitor", f.script)
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			forge, _ := server(t)
			other, requests := server(t)
			ran := func() bool { return f.ran() || requests.Load() > 0 }
			reset := func() {
				os.Remove(f.marker)
				requests.Store(0)
			}
			expand := strings.NewReplacer("$R", f.root, "$S", f.script, "$F", forge+"/repo.git", "$O", other).Replace
			for i := 0; i < len(test.config); i += 2 {
				f.git(f.clone.Dir, "config", "--replace-all", expand(test.config[i]), expand(test.config[i+1]))
			}
			if test.file != "" {
				f.write(f.path(test.file), expand(test.text))
			}
			if test.setup != nil {
				test.setup(f)
			}
			repo, dir := f.clone, f.clone.Dir
			if !test.bare {
				repo, dir = f.work, f.work.WorkTree
				f.write(filepath.Join(dir, "note"), "two\n")
			}
			args := strings.Fields(expand(test.args))
			reset()
			f.plain(dir, args...) // It can fail after the effect.
			if !ran() {
				t.Fatal("the vector has no effect with plain Git")
			}
			f.plain(f.clone.Dir, "update-ref", "-d", "refs/heads/new")
			reset()
			if _, err := f.run(repo, args...); !errors.Is(err, ErrUnsafe) || ran() {
				t.Errorf("err = %v, want ErrUnsafe, ran = %v", err, ran())
			}
		})
	}
}

// Each case changes the configuration file, which is at config, or adds a file.
func TestOddCloneRefused(t *testing.T) {
	t.Parallel()
	type change = func(config string) error
	tests := map[string]change{
		"key before any section": func(config string) error { return os.WriteFile(config, []byte("b=1\n"), 0600) },
		"no configuration":       os.Remove,
		"directory": func(config string) error {
			return errors.Join(os.Remove(config), os.Mkdir(config, 0700))
		},
		"FIFO": func(config string) error {
			return errors.Join(os.Remove(config), syscall.Mkfifo(config, 0600))
		},
		"symbolic link": func(config string) error {
			return errors.Join(os.Rename(config, config+".old"), os.Symlink("config.old", config))
		},
	}
	for _, name := range refused {
		tests[name] = func(config string) error {
			path := filepath.Join(filepath.Dir(config), name)
			return errors.Join(os.MkdirAll(filepath.Dir(path), 0700), os.WriteFile(path, nil, 0600))
		}
	}
	for name, apply := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if err := apply(filepath.Join(f.clone.Dir, "config")); err != nil {
				t.Fatal(err)
			}
			// Without the check, Git waits on the FIFO until this limit.
			f.runner.limit = 30 * time.Second
			if _, err := f.run(f.work, "status"); !errors.Is(err, ErrUnsafe) {
				t.Errorf("err = %v, want ErrUnsafe", err)
			}
		})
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
	t.Parallel()
	f := newFixture(t)
	own := Repo{Dir: f.path("own.git")}
	for _, c := range []Command{
		{Args: []string{"init", "--quiet", "--bare", own.Dir}},
		{Repo: own, Args: []string{"fetch", "--quiet", f.path("seed"), "main:refs/heads/main"}},
		{Repo: own, Args: []string{"rev-parse", "--verify", "main"}},
	} {
		if _, err := f.runner.Run(t.Context(), c); err != nil {
			t.Fatal(c.Args, err)
		}
	}
}

// Allowed keys and files of a workspace must not hide a change.
func TestChangesStayVisible(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// nested makes a repository at a path of the work tree. Its filter runs when Git
// reads its changed file, and .gitmodules asks Git to look inside.
func (f *fixture) nested(path string) string {
	f.t.Helper()
	sub := filepath.Join(f.work.WorkTree, path)
	f.git(f.root, "clone", "--quiet", "--template=", f.path("seed"), sub)
	f.write(filepath.Join(sub, ".git/info/attributes"), "* filter=x\n")
	f.git(sub, "config", "filter.x.clean", f.script)
	f.write(filepath.Join(sub, "note"), "two\n")
	f.write(filepath.Join(f.work.WorkTree, ".gitmodules"), "[submodule \"s\"]\npath="+path+"\nurl=x\nignore=none\n")
	return f.git(sub, "rev-parse", "HEAD")
}

func TestRepositoryInASubmodule(t *testing.T) {
	f := newFixture(t)
	work := f.work.WorkTree
	f.git(work, "update-index", "--add", "--cacheinfo", "160000,"+f.nested("sub")+",sub")
	if f.git(work, "status"); !f.ran() {
		t.Fatal("the vector has no effect with plain Git")
	}
	os.Remove(f.marker)
	update := []string{"update-index", "--add", "--remove", "--", "sub", "note"}
	for _, args := range [][]string{{"status"}, update} {
		if _, err := f.run(f.work, args...); !errors.Is(err, ErrUnsafe) || f.ran() {
			t.Errorf("%v: %v, ran = %v", args, err, f.ran())
		}
	}
	// A repository that appears after the check is not entered either.
	for _, args := range [][]string{{"status"}, {"diff"}, {"diff-files"}, {"diff-index", "HEAD"}, update} {
		if _, err := f.runner.exec(t.Context(), Command{Repo: f.work, Args: args}); err != nil || f.ran() {
			t.Errorf("%v without the check: %v, ran = %v", args, err, f.ran())
		}
	}
}

// These arguments make Git run inside a submodule, so Run refuses them.
func TestArgumentsThatEnterASubmodule(t *testing.T) {
	f := newFixture(t)
	work := f.work.WorkTree
	f.git(work, "update-index", "--add", "--cacheinfo", "160000,"+f.nested("sub")+",sub")
	// A new commit in the submodule, and a diff program for its own "git diff".
	f.git(filepath.Join(work, "sub"), "commit", "--quiet", "--all", "-m", "new")
	f.git(filepath.Join(work, "sub"), "config", "diff.external", f.script)
	f.write(filepath.Join(work, "sub", "note"), "six\n") // Same size, so Git reads it.
	for _, args := range [][]string{{"diff", "--submodule=diff"}, {"diff", "--ignore-submodules=none"},
		{"status", "--no-ignore-submodules"}} {
		c := Command{Repo: f.work, Args: args}
		os.Remove(f.marker)
		if _, err := f.runner.exec(t.Context(), c); err != nil || !f.ran() {
			t.Errorf("%v without the refusal: %v, ran = %v", args, err, f.ran())
		}
		os.Remove(f.marker)
		if _, err := f.runner.Run(t.Context(), c); !errors.Is(err, errArgument) || f.ran() {
			t.Errorf("%v: %v, ran = %v", args, err, f.ran())
		}
	}
}

// The index names no repository here, so only the list of subcommands stops these.
func TestRepositoryOutsideTheIndex(t *testing.T) {
	for _, test := range []struct {
		args    []string
		prepare func(f *fixture)
	}{
		// A repository replaces a file.
		{[]string{"commit", "-a", "--dry-run"}, func(f *fixture) {
			if err := os.Remove(filepath.Join(f.work.WorkTree, "note")); err != nil {
				f.t.Fatal(err)
			}
			f.nested("note")
		}},
		// Another branch has a submodule where the repository is.
		{[]string{"checkout", "other"}, func(f *fixture) {
			work := f.work.WorkTree
			f.git(work, "update-index", "--add", "--cacheinfo", "160000,"+f.git(work, "rev-parse", "HEAD")+",sub")
			commit := f.git(work, "commit-tree", "-p", "HEAD", "-m", "o", f.git(work, "write-tree"))
			f.git(work, "branch", "other", commit)
			f.git(work, "read-tree", "HEAD")
			f.nested("sub")
		}},
	} {
		f := newFixture(t)
		test.prepare(f)
		c := Command{Repo: f.work, Args: test.args, Env: identity}
		if _, err := f.runner.Run(t.Context(), c); !errors.Is(err, errSubcommand) || f.ran() {
			t.Errorf("%v: %v, ran = %v", test.args, err, f.ran())
		}
		if _, err := f.runner.exec(t.Context(), c); err != nil || !f.ran() {
			t.Errorf("%v without the list: %v, ran = %v", test.args, err, f.ran())
		}
	}
	f := newFixture(t)
	for _, name := range []string{"", "-c", "add", "stage", "switch", "rebase", "stash", "merge", "submodule"} {
		if _, err := f.run(f.work, name); !errors.Is(err, errSubcommand) {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// A repository at a submodule path, or where Git keeps the one of a submodule,
// can be a partial clone. A command that looks for a commit there makes Git fetch
// it, with the SSH command of that repository.
func TestNoLazyFetch(t *testing.T) {
	const modules = "clone.git/worktrees/work/modules/s"
	for _, place := range []string{"work/sub", "clone.git/sub", modules} {
		t.Run(place, func(t *testing.T) {
			f := newFixture(t)
			work := f.work.WorkTree
			link := func(digit string) {
				f.git(work, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat(digit, 40)+",sub")
			}
			commit := func(digit, parent string) string {
				link(digit)
				return f.git(work, "commit-tree", "-p", parent, "-m", digit, f.git(work, "write-tree"))
			}
			base := commit("1", "HEAD")
			ours, theirs := commit("2", base), commit("3", base)
			f.git(work, "read-tree", "HEAD")

			hostile, init := f.path(place), []string{"init", "--quiet", "--template="}
			if place == modules {
				// Git takes a repository below modules by its name in .gitmodules.
				init = append(init, "--bare")
				f.write(filepath.Join(work, ".gitmodules"),
					"[submodule \"s\"]\npath=sub\nurl=x\nfetchRecurseSubmodules=true\n")
			}
			f.git(f.root, append(init, hostile)...)
			if place == modules {
				f.git(hostile, "config", "core.bare", "false")
				f.git(hostile, "config", "core.worktree", work)
			}
			for _, setting := range [][]string{
				{"core.repositoryformatversion", "1"}, {"extensions.partialClone", "origin"},
				{"remote.origin.promisor", "true"}, {"remote.origin.url", "ssh://127.0.0.1/x"},
				{"core.sshCommand", f.script + " </dev/null;false"},
			} {
				f.git(hostile, "config", setting[0], setting[1])
			}
			repo := f.work
			if place == "clone.git/sub" {
				repo = f.clone
			}
			for _, args := range [][]string{
				{"merge-tree", "--write-tree", ours, theirs}, {"diff", "--submodule=log", base, ours},
			} {
				run := f.runner.Run
				if args[0] == "diff" {
					run = f.runner.exec // Run refuses --submodule.
				}
				c := Command{Repo: repo, Args: args, Env: []string{"GIT_ALLOW_PROTOCOL=ssh"}}
				os.Remove(f.marker)
				f.runner.exec(t.Context(), c) // A failed fetch or a conflict is an error.
				if !f.ran() {
					t.Fatalf("%s: the vector has no effect with the protocol", args[0])
				}
				os.Remove(f.marker)
				c.Env = nil
				if run(t.Context(), c); f.ran() {
					t.Errorf("%s ran the SSH command", args[0])
				}
			}
			if place != modules {
				return
			}
			// fetch needs the protocol. A gitlink in the index must not take it there.
			link("1")
			os.Remove(f.marker)
			args := []string{"fetch", f.path("seed"), "main:refs/heads/got"}
			if _, err := f.run(f.work, args...); err != nil || f.ran() {
				t.Errorf("fetch: %v, ran = %v", err, f.ran())
			}
			f.git(f.clone.Dir, "update-ref", "-d", "refs/heads/got")
			if f.plain(work, args...); !f.ran() {
				t.Error("fetch: the vector has no effect with plain Git")
			}
		})
	}
}

// A read does not write the index, and Run leaves a lock of another process.
func TestIndex(t *testing.T) {
	t.Parallel()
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
	for _, command := range []string{"status", "update-index"} {
		if _, err := f.run(f.work, command, "."); !errors.Is(err, ErrIndexLocked) {
			t.Errorf("%s: %v", command, err)
		}
	}
	if held, err := os.ReadFile(index + ".lock"); err != nil || string(held) != "held" {
		t.Errorf("lock = %q, %v", held, err)
	}
	// The lock can appear after the first check. Here the trace of Git makes it.
	if err := os.Remove(index + ".lock"); err != nil {
		t.Fatal(err)
	}
	_, err = f.runner.Run(t.Context(), Command{Repo: f.work, Args: []string{"update-index", "--", "note"},
		Env: []string{"GIT_TRACE2_EVENT=" + index + ".lock"}})
	var exit *ExitError
	if !errors.Is(err, ErrIndexLocked) || !errors.As(err, &exit) {
		t.Errorf("late lock: %v", err)
	}
}

func TestRelativePathsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, c := range []Command{
		{Repo: Repo{Dir: "clone.git"}},
		{Repo: Repo{Dir: f.clone.Dir, GitDir: "git", WorkTree: f.work.WorkTree}},
		{Repo: Repo{Dir: f.clone.Dir, GitDir: f.work.GitDir, WorkTree: "work"}},
		{Repo: f.work, Index: "index"},
	} {
		c.Args = []string{"rev-parse", "HEAD"}
		if _, err := f.runner.Run(t.Context(), c); err == nil || err.Error() != "git needs absolute paths" {
			t.Errorf("%+v, %q: %v", c.Repo, c.Index, err)
		}
	}
}

func TestRunErrors(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.runner.limit = time.Nanosecond
	if _, err := f.run(f.clone, "rev-parse", "HEAD"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("time limit: %v", err)
	}
	longer := Command{Repo: f.clone, Args: []string{"rev-parse", "HEAD"}, Limit: time.Minute}
	if _, err := f.runner.Run(t.Context(), longer); err != nil {
		t.Errorf("own limit: %v", err)
	}
	f.runner.limit = timeLimit
	const secret = "synthetic-secret"
	f.git(f.clone.Dir, "config", "url.https://"+secret+"@example.com/.insteadOf", "x:")
	if _, err := f.run(f.clone, "rev-parse", "HEAD"); !errors.Is(err, ErrUnsafe) || strings.Contains(err.Error(), secret) {
		t.Errorf("err = %v", err)
	}
}

func TestRefusedArguments(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, args := range []string{
		"diff --submodule=diff", "diff --submodule", "log -p --submodule=log", "rev-list --sub=diff main",
		"diff --ext-diff", "diff --textconv", "cat-file --textc main:note", "ls-files --recurse-submodules",
		"read-tree --recu HEAD", "fetch --recurse-submodules=yes x", "push --rec=on-demand x",
		"fetch --upload-pack=x y", "ls-remote --upl x y", "ls-remote --exec=x y", "push --exe x y",
		"push --receive-pack=x y", "push --rece x y", "ls-remote --up=x y", "ls-remote --u=x y",
		"push --ex=x y", "push --e=x y", "fetch --recurse-submodules-default=yes x",
	} {
		for _, repo := range []Repo{f.work, f.clone} {
			if _, err := f.run(repo, strings.Fields(args)...); !errors.Is(err, errArgument) {
				t.Errorf("%s: %v", args, err)
			}
		}
	}
	for _, args := range []string{"status --ignore-submodules=none", "status --ignore-s=none", "status --ignore-=none",
		"status --no-ignore-submodules", "status --no-ignore-s"} {
		if _, err := f.run(f.work, strings.Fields(args)...); !errors.Is(err, errArgument) {
			t.Errorf("%s: %v", args, err)
		}
	}
	for _, args := range []string{"status --untracked-files=no", "diff --exit-code --unified=1 --", "status --no-renames"} {
		if _, err := f.run(f.work, strings.Fields(args)...); err != nil {
			t.Errorf("%s: %v", args, err)
		}
	}
	// Without a work tree there is no submodule to enter.
	for _, args := range []string{"diff --ignore-submodules=none main main", "diff --exit-code main main"} {
		if _, err := f.run(f.clone, strings.Fields(args)...); err != nil {
			t.Errorf("%s: %v", args, err)
		}
	}
}

// check-attr only names the filter of a path. It runs no program and no Git, also
// when the commit asks for a filter and a repository is in the work tree.
func TestCheckAttrRunsNothing(t *testing.T) {
	f := newFixture(t)
	work := f.work.WorkTree
	head := f.nested("sub")
	f.write(filepath.Join(work, ".gitattributes"), "* filter=x diff=x\n")
	f.git(work, "add", ".gitattributes", ".gitmodules")
	f.git(work, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
	f.git(work, "commit", "--quiet", "-m", "hostile")
	drivers := []string{"filter.x.clean=" + f.script, "filter.x.smudge=" + f.script, "filter.x.process=" + f.script,
		"diff.x.textconv=" + f.script, "diff.x.command=" + f.script}
	if f.git(work, "status"); !f.ran() {
		t.Fatal("the vector has no effect with plain Git")
	}
	os.Remove(f.marker)
	trace := f.path("trace")
	c := Command{Repo: f.work, Args: []string{"check-attr", "--source=HEAD", "-z", "--stdin", "filter"},
		Stdin: []byte("note\x00sub\x00sub/note\x00"), Config: drivers, Env: []string{"GIT_TRACE2_EVENT=" + trace}}
	want := "note\x00filter\x00x\x00sub\x00filter\x00x\x00sub/note\x00filter\x00x\x00"
	check := func(how string, run func(context.Context, Command) ([]byte, error)) {
		os.Remove(trace)
		out, err := run(t.Context(), c)
		if err != nil || string(out) != want || f.ran() {
			t.Errorf("%s: %q, %v, ran = %v", how, out, err, f.ran())
		}
		if events, err := os.ReadFile(trace); err != nil || strings.Contains(string(events), `"child_start"`) {
			t.Errorf("%s started a process: %v", how, err)
		}
	}
	// The index has a submodule with a repository, so Run refuses the work tree.
	check("without the check", f.runner.exec)
	f.git(work, "update-index", "--force-remove", "sub")
	check("Run", f.runner.Run)
}

func TestPruneAndRepackBareOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cmds := [][]string{
		{"prune", "--dry-run", "--expire=24.hours.ago"},
		{"repack", "-A", "-d", "-l", "-n", "-q", "--unpack-unreachable=24.hours.ago"},
	}
	for _, args := range cmds {
		if _, err := f.run(f.clone, args...); err != nil {
			t.Errorf("bare clone %v: %v", args, err)
		}
		for name, repo := range map[string]Repo{"work tree": f.work, "no repo": {}} {
			if _, err := f.run(repo, args...); !errors.Is(err, errSubcommand) {
				t.Errorf("%s %v: got %v, want errSubcommand", name, args, err)
			}
		}
	}
	f.git(f.clone.Dir, "config", "core.fsmonitor", f.script)
	for _, args := range cmds {
		if _, err := f.run(f.clone, args...); !errors.Is(err, ErrUnsafe) || f.ran() {
			t.Errorf("tampered clone %v: got %v, ran=%v", args, err, f.ran())
		}
	}
}

// Tests that exec freshly written scripts stay serial to avoid Linux ETXTBSY
// when a sibling parallel test forks while a script file is open for writing.
func TestSubmoduleScanner(t *testing.T) {
	oid := strings.Repeat("a", 40)
	input := strings.Join([]string{
		"100644 " + oid + " 0\tregular/file", "160000 " + oid + " 0\tsub/one",
		"160000\tnot-a-submodule", "160000 no-tab-entry", "", "120000 " + oid + " 0\tsymlink",
		"160000 " + oid + " 0\tsub with spaces/two", "100755 " + oid + " 0\texec", "160000 " + oid + " 0\ttrailing",
	}, "\x00")
	want := []string{"sub/one", "sub with spaces/two", "trailing"}
	feed := func(s *submoduleScanner, data string, size int) {
		for i := 0; i < len(data); i += size {
			j := min(i+size, len(data))
			if n, err := s.Write([]byte(data[i:j])); err != nil || n != j-i {
				t.Fatalf("size=%d Write(%d:%d) = %d, %v", size, i, j, n, err)
			}
		}
	}
	for _, size := range []int{1, 2, 3, 7, 13, len(input)} {
		var stopped bool
		scan := &submoduleScanner{maxEntry: maxSubmoduleEntry, stop: func() { stopped = true }}
		feed(scan, input, size)
		scan.finish()
		if scan.cut || stopped || !slices.Equal(scan.paths, want) {
			t.Errorf("size=%d: cut=%v stopped=%v paths=%q, want %q", size, scan.cut, stopped, scan.paths, want)
		}
	}
	prefix := "160000 " + oid + " 0\t"
	exact := &submoduleScanner{maxEntry: maxSubmoduleEntry}
	feed(exact, prefix+strings.Repeat("x", maxSubmoduleEntry-len(prefix))+"\x00", maxSubmoduleEntry)
	if exact.cut || len(exact.paths) != 1 {
		t.Errorf("exact limit: cut=%v len=%d", exact.cut, len(exact.paths))
	}
	for _, pfx := range []string{prefix, "100644 " + oid + " 0\t"} {
		data := pfx + strings.Repeat("x", maxSubmoduleEntry+1-len(pfx))
		for _, size := range []int{1, len(data)} {
			var stopped bool
			scan := &submoduleScanner{maxEntry: maxSubmoduleEntry, stop: func() { stopped = true }}
			feed(scan, data, size)
			if !scan.cut || !stopped {
				t.Errorf("pfx=%q size=%d: cut=%v stopped=%v", pfx[:7], size, scan.cut, stopped)
			}
		}
	}
	f := newFixture(t)
	script := f.path("runaway-git")
	f.write(script, fmt.Sprintf("#!/bin/sh\nhead -c %d /dev/zero | tr '\\0' 'x'\n", maxSubmoduleEntry+1024))
	r, err := New(script)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.checkSubmodules(t.Context(), Command{Repo: f.work}); !errors.Is(err, ErrOutputTooLarge) {
		t.Errorf("exec runaway: err = %v, want ErrOutputTooLarge", err)
	}
	var stopped bool
	capped := &submoduleScanner{maxEntry: maxSubmoduleEntry, maxTotal: 20, stop: func() { stopped = true }}
	feed(capped, prefix+"sub/12345678\x00"+prefix+"sub/12345678", maxSubmoduleEntry)
	capped.finish()
	if !capped.cut || !stopped {
		t.Errorf("aggregate cap: cut=%v stopped=%v, want true/true", capped.cut, stopped)
	}
}

func (f *fixture) countingRunner(t *testing.T) func(string) int {
	t.Helper()
	logFile, wrapper := f.path("git-calls.log"), f.path("git-wrapper.sh")
	f.write(wrapper, fmt.Sprintf("#!/bin/sh\nskip=0\nfor arg in \"$@\"; do\n  if [ \"$skip\" -eq 1 ]; then skip=0; continue; fi\n  case \"$arg\" in -c) skip=1 ;; --attr-source=*) ;; *) printf '%%s\\n' \"$arg\" >>'%s'; break ;; esac\ndone\nexec '%s' \"$@\"\n", logFile, f.runner.path))
	r, err := New(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	f.runner = r
	return func(want string) int {
		data, err := os.ReadFile(logFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		n := 0
		for line := range strings.SplitSeq(string(data), "\n") {
			if line == want {
				n++
			}
		}
		return n
	}
}

func TestVerificationCacheBehavior(t *testing.T) {
	t.Run("hits_and_negative_controls", func(t *testing.T) {
		f := newFixture(t)
		count := f.countingRunner(t)
		head := f.git(f.clone.Dir, "rev-parse", "main")
		f.git(f.work.WorkTree, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
		for range 2 {
			if _, err := f.run(f.work, "status"); err != nil {
				t.Fatal(err)
			}
		}
		if count("config") != 1 || count("ls-files") != 1 {
			t.Fatalf("calls = (config:%d ls-files:%d), want (1 1)", count("config"), count("ls-files"))
		}
		subGit := filepath.Join(f.work.WorkTree, "sub", ".git")
		f.write(subGit, "gitdir: nowhere\n")
		if _, err := f.run(f.work, "status"); !errors.Is(err, ErrUnsafe) || count("ls-files") != 1 {
			t.Errorf("sub/.git: err=%v ls-files=%d", err, count("ls-files"))
		}
		if err := os.Remove(subGit); err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(f.clone.Dir, "config")
		info, err := os.Stat(cfg)
		orig, err2 := os.ReadFile(cfg)
		if err := errors.Join(err, err2); err != nil {
			t.Fatal(err)
		}
		tampered := strings.Replace(string(orig), "bare", "barf", 1)
		if tampered == string(orig) || len(tampered) != len(orig) {
			t.Fatal("failed to flip 1 byte in config")
		}
		if err := errors.Join(os.WriteFile(cfg, []byte(tampered), info.Mode().Perm()), os.Chtimes(cfg, info.ModTime(), info.ModTime())); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := f.run(f.work, "status"); !errors.Is(err, ErrUnsafe) {
				t.Errorf("1-byte config flip: err = %v, want ErrUnsafe", err)
			}
		}
		if count("config") != 3 {
			t.Errorf("config calls after tamper = %d, want 3", count("config"))
		}
	})
	t.Run("oversize_and_uncacheable_index", func(t *testing.T) {
		for _, mode := range []string{"oversize-config", "split-index", "missing-index", "symlink-index", "env-override"} {
			t.Run(mode, func(t *testing.T) {
				f := newFixture(t)
				count := f.countingRunner(t)
				index, wantCmd := filepath.Join(f.work.GitDir, "index"), "ls-files"
				var env []string
				var err error
				switch mode {
				case "oversize-config":
					cfg := filepath.Join(f.clone.Dir, "config")
					orig, rerr := os.ReadFile(cfg)
					err, wantCmd = errors.Join(rerr, os.WriteFile(cfg, append(orig, "#"+strings.Repeat("a", maxConfigCacheBytes)+"\n"...), 0600)), "config"
				case "split-index":
					f.write(filepath.Join(f.work.GitDir, "sharedindex.deadbeef"), "")
				case "missing-index":
					err = os.Remove(index)
				case "symlink-index":
					err = errors.Join(os.Rename(index, index+".real"), os.Symlink(index+".real", index))
				case "env-override":
					env = []string{"GIT_INDEX_FILE=" + index}
				}
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if _, err := f.runner.Run(t.Context(), Command{Repo: f.work, Args: []string{"status"}, Env: env}); err != nil {
						t.Fatal(err)
					}
				}
				if got := count(wantCmd); got != 2 {
					t.Errorf("%s: %s calls = %d, want 2", mode, wantCmd, got)
				}
			})
		}
	})
	t.Run("bounded_eviction_and_concurrency", func(t *testing.T) {
		f := newFixture(t)
		for i := range maxCacheEntries + 16 {
			k := fileDigestKey{path: fmt.Sprintf("/repo/%d/config", i), sha256: sha256.Sum256(fmt.Appendf(nil, "%d", i))}
			cachePut(&f.runner.cacheMu, &f.runner.configCache, k, struct{}{})
			cachePut(&f.runner.cacheMu, &f.runner.indexCache, k, []string{"sub"})
		}
		if len(f.runner.configCache) > maxCacheEntries || len(f.runner.indexCache) > maxCacheEntries {
			t.Errorf("cache sizes = (%d, %d), want <= %d", len(f.runner.configCache), len(f.runner.indexCache), maxCacheEntries)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 8 {
					if _, err := f.run(f.work, "status"); err != nil {
						errs <- err
						return
					}
					if _, err := f.run(f.clone, "rev-parse", "HEAD"); err != nil {
						errs <- err
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("concurrent run: %v", err)
		}
	})
	t.Run("snapshot_prevents_aba", func(t *testing.T) {
		f := newFixture(t)
		realGit, cfg, idx := f.runner.path, filepath.Join(f.clone.Dir, "config"), filepath.Join(f.work.GitDir, "index")
		safeCfg, err := os.ReadFile(cfg)
		safeIdx, err2 := os.ReadFile(idx)
		if err := errors.Join(err, err2); err != nil {
			t.Fatal(err)
		}
		safeCfgCopy, safeIdxCopy := f.path("safe.cfg"), f.path("safe.idx")
		f.write(safeCfgCopy, string(safeCfg))
		if err := os.WriteFile(safeIdxCopy, safeIdx, 0600); err != nil {
			t.Fatal(err)
		}
		wrapper := f.path("aba-git.sh")
		f.write(wrapper, fmt.Sprintf("#!/bin/sh\nskip=0; sub=''; prev=''\nfor arg in \"$@\"; do\n  if [ \"$skip\" -eq 1 ]; then skip=0; continue; fi\n  if [ -z \"$sub\" ]; then\n    case \"$arg\" in -c) skip=1 ;; --attr-source=*) ;; *) sub=\"$arg\" ;; esac\n  elif [ \"$sub\" = config ] && [ \"$prev\" = --file ]; then\n    [ \"$arg\" != '%s' ] || exit 99\n    cp '%s' '%s'\n  fi\n  prev=\"$arg\"\ndone\nif [ \"$sub\" = ls-files ]; then\n  [ \"$GIT_INDEX_FILE\" != '%s' ] || exit 98\n  cp '%s' '%s'\nfi\nexec '%s' \"$@\"\n", cfg, safeCfgCopy, cfg, idx, safeIdxCopy, idx, realGit))
		r, err := New(wrapper)
		if err != nil {
			t.Fatal(err)
		}
		f.runner = r
		// Unsafe config swapped to safe during git config must still fail and stay uncached.
		badCfg := strings.Replace(string(safeCfg), "bare", "barf", 1)
		if err := os.WriteFile(cfg, []byte(badCfg), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.run(f.work, "status"); !errors.Is(err, ErrUnsafe) || strings.Contains(err.Error(), "exit status") {
			t.Errorf("config ABA: err = %v, want ErrUnsafe from disallowed key", err)
		}
		badKey := fileDigestKey{path: cfg, sha256: sha256.Sum256([]byte(badCfg))}
		if _, cached := cacheGet(&r.cacheMu, r.configCache, badKey); cached {
			t.Error("unsafe config digest was cached after ABA swap")
		}
		// Index with sub swapped to clean index during ls-files must still fail and stay uncached.
		head := f.git(f.clone.Dir, "rev-parse", "main")
		f.git(f.work.WorkTree, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
		badIdx, err := os.ReadFile(idx)
		if err != nil {
			t.Fatal(err)
		}
		f.write(filepath.Join(f.work.WorkTree, "sub", ".git"), "gitdir: nowhere\n")
		if _, err := f.run(f.work, "status"); !errors.Is(err, ErrUnsafe) || strings.Contains(err.Error(), "exit status") {
			t.Errorf("index ABA: err = %v, want ErrUnsafe from submodule check", err)
		}
		if afterIdx, err := os.ReadFile(idx); err != nil || string(afterIdx) != string(safeIdx) {
			t.Errorf("expected wrapper to swap live index during ls-files: err=%v", err)
		}
		badIdxKey := fileDigestKey{path: idx, sha256: sha256.Sum256(badIdx)}
		if _, cached := cacheGet(&r.cacheMu, r.indexCache, badIdxKey); cached {
			t.Error("unsafe index digest was cached after ABA swap")
		}
	})
}
