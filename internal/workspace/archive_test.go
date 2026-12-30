//go:build linux || darwin

package workspace

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/sandbox"
)

type archiveFixture struct {
	*fixture
	stateDir, seed, base string
	commits              []string // Only the workspace has them.
	published            string
}

func newArchive(t *testing.T) *archiveFixture {
	t.Helper()
	f := &archiveFixture{fixture: newFixture(t)}
	root := filepath.Dir(f.repo.Dir)
	f.stateDir, f.seed = filepath.Join(root, "state"), filepath.Join(root, "seed")
	f.base = f.id("HEAD")
	return f
}

func (f *archiveFixture) id(rev string) string {
	f.t.Helper()
	out, err := f.command(f.repo.WorkTree, "rev-parse", rev).Output()
	f.do(err)
	return strings.TrimSpace(string(out))
}

// work is the current state, confirmed.
func (f *archiveFixture) work() work {
	f.t.Helper()
	state, err := f.take("absent")
	f.do(err)
	return work{Repository: "sample", Handle: "work-1", Repo: f.repo, Base: f.base, State: state, Commits: f.commits, Published: f.published}
}

func (f *archiveFixture) save(limit int64, scan Scan) (string, error) {
	f.t.Helper()
	return f.saveCtx(f.t.Context(), limit, scan)
}

func (f *archiveFixture) saveCtx(ctx context.Context, limit int64, scan Scan) (string, error) {
	f.t.Helper()
	return saveArchive(ctx, f.git, f.stateDir, limit, f.work(), scan)
}

// kept lists the directory of the archives.
func (f *archiveFixture) kept() []string {
	entries, _ := os.ReadDir(filepath.Join(f.stateDir, "archives"))
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// restoreScript returns the commands that the documentation gives a person.
func restoreScript(t *testing.T) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("..", "..", "docs", "workspaces.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(strings.ReplaceAll(string(text), "\r\n", "\n"), "##### Read an archive\n")
	_, after, block := strings.Cut(after, "```sh\n")
	script, _, end := strings.Cut(after, "```")
	if !found || !block || !end {
		t.Fatal("no script")
	}
	return script
}

func TestRestore(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*archiveFixture){
		"clean": func(*archiveFixture) {},
		"files": func(f *archiveFixture) {
			f.write("a", "new\n")
			f.write("new/deep/n", "n\n")
			f.write("x", "#!/bin/sh\n")
			f.do(os.Chmod(f.path("x"), 0o700))
			f.do(os.RemoveAll(f.path("d")))
			f.write("d", "now a file\n")
			f.remove("l")
			f.write("l/in", "was a link\n")
		},
		"index": func(f *archiveFixture) {
			f.write("a", "staged only\n")
			f.run("add", "a")
			f.write("a", "one\n")
			f.write("i", "")
			f.run("add", "-N", "i")
			f.run("mv", "d/b", "moved")
		},
		// "rm" in the restore must not follow the link to a file outside.
		"index path below a link": func(f *archiveFixture) {
			outside := filepath.Join(filepath.Dir(f.repo.Dir), "outside")
			f.do(os.Mkdir(outside, 0o700))
			f.do(os.WriteFile(filepath.Join(outside, "in"), []byte("keep\n"), 0o600))
			f.do(os.Symlink(outside, f.path("esc")))
			f.run("add", "esc")
			f.run("commit", "--quiet", "-m", "link")
			f.run("rm", "--quiet", "--cached", "esc")
			f.run("update-index", "--add", "--cacheinfo", "100644,"+f.id("HEAD:a")+",esc/in")
		},
		"attributes": func(f *archiveFixture) {
			f.commit(".gitattributes", "*.txt text eol=crlf\n")
			f.commit("t.txt", "a\nb\n")
		},
		"commits": func(f *archiveFixture) {
			f.commit("side", "kept commit\n")
			f.commits = []string{f.id("HEAD")}
			f.run("reset", "--quiet", "--hard", f.base)
			f.commit("a", "committed\n")
			f.commit("big", strings.Repeat("x", 9<<20))
			f.write("a", "and changed\n")
		},
		"nested": func(f *archiveFixture) {
			f.run("init", "--quiet", "--template=", "n")
			f.write("n/x", "inner\n")
			f.plain(f.path("n"), "add", "x")
			f.plain(f.path("n"), "commit", "--quiet", "-m", "inner")
			f.write("n/x", "inner, changed\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newArchive(t)
			change(f)
			want := f.work()
			saved, err := f.save(64<<20, nil)
			f.do(err)
			file := filepath.Join(f.stateDir, "archives", saved+".tar")
			info, err := os.Stat(file)
			f.do(err)
			if !archiveName.MatchString(saved+".tar") || info.Mode().Perm() != 0o600 || len(f.kept()) != 1 {
				t.Fatal(saved, info.Mode(), f.kept())
			}
			m := readManifest(t, file)
			if m.Repository != "sample" || m.Handle != "work-1" || m.Head != want.State.Head || m.Base != f.base ||
				m.Snapshot != want.State.Snapshot || m.Created.IsZero() || !slices.Equal(m.Commits, f.commits) {
				t.Errorf("manifest %+v", m)
			}

			out, err := filepath.EvalSymlinks(t.TempDir())
			f.do(err)
			sh := exec.CommandContext(t.Context(), "sh", "-c", restoreScript(t))
			sh.Dir = out
			sh.Env = append(sandbox.Git(t.Context(), out).Env, "REMOTE="+f.seed, "ARCHIVE="+file, "GIT_TEMPLATE_DIR=",
				// A setting of the person that changes line ends.
				"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.autocrlf", "GIT_CONFIG_VALUE_0=true")
			if msg, err := sh.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, msg)
			}
			// Take wants the layout of a workspace.
			restored, gitDir := filepath.Join(out, "restored"), filepath.Join(out, "git")
			if name == "nested" {
				f.plain(restored, "init", "--quiet", "--template=", "n")
				f.plain(filepath.Join(restored, "n"), "fsck")
				f.plain(filepath.Join(restored, "n"), "cat-file", "-e", "HEAD:x")
			}
			f.plain(restored, "remote", "remove", "origin")
			f.do(os.Rename(filepath.Join(restored, ".git"), gitDir))
			f.do(os.WriteFile(filepath.Join(restored, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600))
			got, err := Take(t.Context(), f.git, gitcmd.Repo{Dir: gitDir, GitDir: gitDir, WorkTree: restored}, "absent")
			f.do(err)
			// A nested repository can differ in empty directories only, which no
			// snapshot covers.
			if got.Snapshot != want.State.Snapshot || got.Head != want.State.Head || !slices.Equal(got.Changes, want.State.Changes) ||
				!maps.Equal(got.Hidden, want.State.Hidden) {
				t.Fatalf("got %v, want %v", got.Changes, want.State.Changes)
			}
			if name == "index path below a link" {
				_, err := os.Stat(filepath.Join(filepath.Dir(f.repo.Dir), "outside", "in"))
				f.do(err)
			}
			for _, id := range f.commits {
				f.plain(restored, "--git-dir="+gitDir, "cat-file", "-e", id+":side")
			}
		})
	}
}

func readManifest(t *testing.T, file string) (m manifest) {
	t.Helper()
	in, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	for r := tar.NewReader(in); ; {
		header, err := r.Next()
		if err != nil {
			t.Fatal("no manifest:", err)
		}
		if header.Name != "manifest.json" {
			continue
		}
		content, err := io.ReadAll(r)
		if err == nil {
			err = json.Unmarshal(content, &m)
		}
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
}

func TestArchiveRefused(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 1<<20)
	for name, test := range map[string]struct {
		change func(*archiveFixture)
		limit  int64
		want   string
	}{
		"new credential":    {func(f *archiveFixture) { f.write("d/.env", "x") }, 1 << 20, `credential file is not archived, move or delete it "d/.env"`},
		"staged credential": {func(f *archiveFixture) { f.write("k.pem", "x"); f.run("add", "k.pem"); f.remove("k.pem") }, 1 << 20, `"k.pem"`},
		"nested credential": {func(f *archiveFixture) { f.write("n/.git/id_rsa", "x") }, 1 << 20, `"n/.git/id_rsa"`},
		// Another path with the same content does not hide the name.
		"staged credential with a twin": {func(f *archiveFixture) {
			f.write(".env", "x")
			f.write("z", "x")
			f.run("add", ".env", "z")
			f.remove(".env")
		}, 1 << 20, `git restore --staged ".env"`},
		"linked worktree": {func(f *archiveFixture) { f.run("worktree", "add", "--quiet", "--detach", "n") },
			1 << 20, `elsewhere, which no archive would have, move or remove it "n/.git"`},
		"separate git directory": {func(f *archiveFixture) {
			f.run("init", "--quiet", "--template=", "--separate-git-dir="+f.repo.Dir+"-other", "n")
		}, 1 << 20, `"n/.git"`},
		"linked git directory": {func(f *archiveFixture) {
			f.run("init", "--quiet", "--template=", "n")
			f.do(os.Rename(f.path("n/.git"), f.path("elsewhere")))
			f.do(os.Symlink("../elsewhere", f.path("n/.git")))
		}, 1 << 20, `"n/.git"`},
		"linked objects": {func(f *archiveFixture) {
			f.run("init", "--quiet", "--template=", "n")
			f.do(os.RemoveAll(f.path("n/.git/objects")))
			f.do(os.Symlink(filepath.Join(f.repo.Dir, "objects"), f.path("n/.git/objects")))
		}, 1 << 20, `"n/.git/objects"`},
		"alternates": {func(f *archiveFixture) {
			f.run("init", "--quiet", "--template=", "n")
			f.write("n/.git/objects/info/alternates", filepath.Join(f.repo.Dir, "objects")+"\n")
		}, 1 << 20, `"n/.git/objects/info/alternates"`},
		"common directory": {func(f *archiveFixture) { f.write("n/.git/commondir", "../..\n") }, 1 << 20, `"n/.git/commondir"`},
		"credential in history": {func(f *archiveFixture) {
			f.commit("id_rsa", "x")
			f.run("rm", "--quiet", "id_rsa")
			f.run("commit", "--quiet", "-m", "gone")
		}, 1 << 20, `credential file, which is not archived, ask the operator "id_rsa"`},
		"large file":   {func(f *archiveFixture) { f.write("n", big) }, 1 << 19, "larger than an archive"},
		"large commit": {func(f *archiveFixture) { f.commit("n", big) }, 1 << 19, "larger than an archive"},
		"many parts":   {func(f *archiveFixture) { f.write("n", "x") }, 1000, "larger than an archive"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newArchive(t)
			test.change(f)
			got, err := f.save(test.limit, nil)
			var local LocalError
			if got != "" || !errors.As(err, &local) || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %q, %v; want %q", got, err, test.want)
			}
			if kept := f.kept(); len(kept) != 0 {
				t.Error("left", kept)
			}
		})
	}
}

// A version that the target or the remote branch has is not refused, and what a
// refusal advises leads to an archive.
func TestArchiveCredentialAdvice(t *testing.T) {
	t.Parallel()
	f := newArchive(t)
	f.commit("test.pem", "public\n")
	f.commit(".env.example", "A=\n")
	f.base = f.id("HEAD")
	saves := func(when string) {
		t.Helper()
		if _, err := f.save(1<<20, nil); err != nil {
			t.Fatal(when, err)
		}
	}
	refused := func(want string) {
		t.Helper()
		if _, err := f.save(1<<20, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%v, want %q", err, want)
		}
	}
	f.write(".env.example", "A=1\n")
	saves("a template")
	f.write("test.pem", "changed\n")
	refused("move or delete it")
	f.remove("test.pem")
	saves("a tracked file that was deleted")

	f.write("test.pem", "staged\n")
	f.run("add", "test.pem")
	f.remove("test.pem")
	refused("git restore --staged")
	f.run("restore", "--staged", "test.pem")
	saves("unstaged")

	// A file that the remote branch has, changed and then deleted.
	f.run("restore", "test.pem")
	f.commit("id_rsa", "pushed\n")
	refused("the commit " + f.id("HEAD"))
	f.published = f.id("HEAD")
	f.remove("id_rsa")
	saves("published")

	// A commit that was taken back still counts, and is named.
	f.published = ""
	f.run("restore", "id_rsa")
	lost := f.id("HEAD")
	f.run("reset", "--quiet", "--hard", f.base)
	f.commits = []string{lost}
	refused("the commit " + lost)
}

// The scan gets what is in no commit, the commits, and no archive follows a
// refusal of it.
// A merge of the target branch does not make the files of the target files of
// the workspace. A file that the merge itself adds is one.
func TestArchiveCredentialMerge(t *testing.T) {
	t.Parallel()
	for _, own := range []bool{false, true} {
		f := newArchive(t)
		f.run("checkout", "--quiet", "--detach")
		f.commit("fixture.pem", "of the target\n")
		target := f.id("HEAD")
		f.run("reset", "--quiet", "--hard", f.base)
		f.commit("side", "own work\n")
		f.run("merge", "--quiet", "--no-ff", "--no-commit", target)
		if own {
			f.write("merged.pem", "added by the merge\n")
			f.run("add", "merged.pem")
		}
		f.run("commit", "--quiet", "-m", "merge")
		merge := f.id("HEAD")
		f.commit("after", "more\n")
		f.base = target
		_, err := f.save(1<<20, nil)
		if !own {
			f.do(err)
		} else if err == nil || !strings.Contains(err.Error(), "the commit "+merge) ||
			!strings.Contains(err.Error(), `"merged.pem"`) || strings.Contains(err.Error(), "fixture.pem") {
			t.Error(err)
		}
	}
}

func TestArchiveScan(t *testing.T) {
	t.Parallel()
	f := newArchive(t)
	f.commit("c", "committed")
	f.write("a", "staged")
	f.run("add", "a")
	f.write("a", "on disk")
	// The same content at a second path, which the scan gets by its name too.
	f.write("t", "staged")
	f.run("add", "t")
	f.remove("t")
	f.write("n/.git/config", "nested")
	f.do(os.Symlink("target", f.path("link")))
	var seen []string
	var commits []string
	refusal := errors.New("refused")
	got, err := f.save(1<<20, func(_ context.Context, files []hook.File, ids []string) error {
		if kept := f.kept(); len(kept) != 0 {
			t.Errorf("archive file existed during scan: %v", kept)
		}
		for _, file := range files {
			seen = append(seen, file.Mode+" "+file.Path+" "+string(file.Content))
		}
		commits = ids
		return refusal
	})
	slices.Sort(seen)
	want := []string{"100644 a on disk", "100644 a staged", "100644 n/.git/config nested", "100644 t staged", "120000 link target"}
	if got != "" || err != refusal || !slices.Equal(seen, want) || !slices.Equal(commits, []string{f.id("HEAD")}) {
		t.Errorf("%q, %v: %q %q", got, err, seen, commits)
	}
	if kept := f.kept(); len(kept) != 0 {
		t.Error("left", kept)
	}
}

func TestArchiveScanLimitsAndRoundTrip(t *testing.T) {
	oldFiles, oldBytes := archiveScanMaxFiles, archiveScanMaxBytes
	t.Cleanup(func() { archiveScanMaxFiles, archiveScanMaxBytes = oldFiles, oldBytes })

	for _, test := range []struct {
		name     string
		maxFiles int
		maxBytes int64
		setup    func(*archiveFixture)
		wantErr  error
	}{
		{"worktree bytes", oldFiles, 5, func(f *archiveFixture) { f.write("n", "123456") }, errTooLarge},
		{"worktree files", 1, oldBytes, func(f *archiveFixture) { f.write("n1", "a"); f.write("n2", "b") }, errTooLarge},
		{"staged bytes", oldFiles, 5, func(f *archiveFixture) { f.write("s", "123456"); f.run("add", "s"); f.remove("s") }, errTooLarge},
		{"staged files", 1, oldBytes, func(f *archiveFixture) {
			f.write("s1", "a")
			f.write("s2", "b")
			f.run("add", "s1", "s2")
			f.remove("s1")
			f.remove("s2")
		}, errTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newArchive(t)
			test.setup(f)
			archiveScanMaxFiles, archiveScanMaxBytes = test.maxFiles, test.maxBytes
			called := false
			got, err := f.save(1<<20, func(context.Context, []hook.File, []string) error {
				called = true
				return nil
			})
			if got != "" || !errors.Is(err, test.wantErr) || called || len(f.kept()) != 0 {
				t.Fatalf("got %q, err %v, called %v, kept %v", got, err, called, f.kept())
			}
		})
	}

	t.Run("round trip", func(t *testing.T) {
		archiveScanMaxFiles, archiveScanMaxBytes = oldFiles, oldBytes
		f := newArchive(t)
		f.commit("c", "committed\n")
		f.write("a", "staged\n")
		f.run("add", "a")
		f.write("a", "disk\n")
		f.do(os.Symlink("target", f.path("link")))
		want := f.work()
		scanned := false
		saved, err := f.save(64<<20, func(context.Context, []hook.File, []string) error {
			if kept := f.kept(); len(kept) != 0 {
				t.Errorf("archive file existed during scan: %v", kept)
			}
			scanned = true
			return nil
		})
		f.do(err)
		if !scanned {
			t.Fatal("scan was not called")
		}
		file := filepath.Join(f.stateDir, "archives", saved+".tar")
		out, err := filepath.EvalSymlinks(t.TempDir())
		f.do(err)
		sh := exec.CommandContext(t.Context(), "sh", "-c", restoreScript(t))
		sh.Dir = out
		sh.Env = append(sandbox.Git(t.Context(), out).Env, "REMOTE="+f.seed, "ARCHIVE="+file, "GIT_TEMPLATE_DIR=")
		if msg, err := sh.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, msg)
		}
		restored, gitDir := filepath.Join(out, "restored"), filepath.Join(out, "git")
		f.plain(restored, "remote", "remove", "origin")
		f.do(os.Rename(filepath.Join(restored, ".git"), gitDir))
		f.do(os.WriteFile(filepath.Join(restored, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600))
		got, err := Take(t.Context(), f.git, gitcmd.Repo{Dir: gitDir, GitDir: gitDir, WorkTree: restored}, "absent")
		f.do(err)
		if got.Snapshot != want.State.Snapshot || got.Head != want.State.Head || !slices.Equal(got.Changes, want.State.Changes) {
			t.Fatalf("got %v, want %v", got.Changes, want.State.Changes)
		}
	})
}

func TestArchiveChanging(t *testing.T) {
	t.Parallel()
	f := newArchive(t)
	f.write("n", "first")
	// The file is back before the next look, so only its sum can tell.
	ctx := withHooks(t.Context(), hooks{step: func(now string) {
		switch now {
		case "reading n":
			f.write("n", "other")
		case "written":
			f.write("n", "first")
		}
	}})
	if got, err := f.saveCtx(ctx, 1<<20, nil); got != "" || !errors.Is(err, errChanged) || len(f.kept()) != 0 {
		t.Error(got, err, f.kept())
	}
}

// TestArchiveKilled is the process that the next test starts and kills.
func TestArchiveKilled(t *testing.T) {
	when := os.Getenv("ARCHIVE_TEST_KILL")
	if when == "" {
		t.Skip("only a helper process")
	}
	var w work
	if err := json.Unmarshal([]byte(os.Getenv("ARCHIVE_TEST_WORK")), &w); err != nil {
		t.Fatal(err)
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	git, err := gitcmd.New(bin)
	if err != nil {
		t.Fatal(err)
	}
	step = func(now string) {
		if now == when {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	_, err = saveArchive(t.Context(), git, os.Getenv("ARCHIVE_TEST_STATE"), 1<<20, w, nil)
	t.Fatal("the process was not killed: ", err)
}

// A killed save leaves no file with the name of an archive.
func TestArchiveAfterKill(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"reading n", "written"} {
		f := newArchive(t)
		f.write("n", "n")
		w, err := json.Marshal(f.work())
		f.do(err)
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestArchiveKilled$")
		child.Env = append(os.Environ(), "ARCHIVE_TEST_KILL="+at, "ARCHIVE_TEST_WORK="+string(w), "ARCHIVE_TEST_STATE="+f.stateDir)
		out, err := child.CombinedOutput()
		if status, ok := child.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
			t.Fatalf("%v: %s", err, out)
		}
		if kept := f.kept(); len(kept) != 1 || !strings.HasSuffix(kept[0], ".tmp") {
			t.Fatalf("%s: left %v", at, kept)
		}
		if _, err := f.save(1<<20, nil); err != nil || len(f.kept()) != 2 {
			t.Fatal("no repeat:", err, f.kept())
		}
	}
}

func TestExpire(t *testing.T) {
	t.Parallel()
	f := newArchive(t)
	old, err := f.save(1<<20, nil)
	f.do(err)
	fresh, err := f.save(1<<20, nil)
	f.do(err)
	dir := filepath.Join(f.stateDir, "archives")
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Error("the directory of the archives:", info.Mode(), err)
	}
	outside := filepath.Join(filepath.Dir(f.repo.Dir), "outside")
	link := "archive-" + strings.Repeat("a", 26) + ".tar"
	other := []string{"notes", old + ".tar.bak", "archive-short.tar", "archive-short.tmp"}
	// What a killed save leaves.
	f.do(os.WriteFile(filepath.Join(dir, old+".tmp"), nil, 0o600))
	for _, name := range other {
		f.do(os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	f.do(os.WriteFile(outside, nil, 0o600))
	f.do(os.Symlink(outside, filepath.Join(dir, link)))
	past := time.Now().Add(-48 * time.Hour)
	for _, name := range append(slices.Clone(other), old+".tar", old+".tmp") {
		f.do(os.Chtimes(filepath.Join(dir, name), past, past))
	}
	f.do(os.Chtimes(outside, past, past))
	if Expire(f.stateDir, 0) == nil {
		t.Error("no age")
	}
	f.do(Expire(f.stateDir, 24*time.Hour))
	want := append(slices.Clone(other), fresh+".tar", link)
	slices.Sort(want)
	if got := f.kept(); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	// The link itself is new, so only a very short age would remove it.
	f.do(Expire(f.stateDir, time.Nanosecond))
	if _, err := os.Lstat(filepath.Join(dir, link)); err != nil {
		t.Error("removed a link")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error(err)
	}
}
