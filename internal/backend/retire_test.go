//go:build linux || darwin

package backend

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

func (f *publishing) retire(session string) string {
	f.t.Helper()
	got := f.call(f.loaded(), session, "retire", `{"handle":"`+f.handle+`"}`)
	if strings.Contains(got, writeMarker) || strings.Contains(got, marker) || strings.Contains(got, f.root) {
		f.t.Error("the reply shows too much:", got)
	}
	return got
}

// stays expects a refusal that removed nothing.
func (f *publishing) stays(got string, parts ...string) {
	f.t.Helper()
	want(f.t, got, parts...)
	if _, err := os.Stat(filepath.Join(f.dir, ".git")); err != nil {
		f.t.Error("removed:", got)
	}
	want(f.t, f.lanes(), f.handle)
}

func (f *publishing) removed(got, kept string) {
	f.t.Helper()
	want(f.t, got, `"outcome":"ok"`, `"repository":"sample","handle":"`+f.handle+`","kept":[`+kept+`]`)
	if _, err := os.Lstat(f.dir); !os.IsNotExist(err) {
		f.t.Error("not removed", err)
	}
	if lanes := f.lanes(); strings.Contains(lanes, f.handle) {
		f.t.Error(lanes)
	}
	want(f.t, f.retire("one"), `"unknown_workspace"`)
}

func TestRetire(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	// Neither a write token nor a repeat is needed.
	if err := os.Remove(filepath.Join(f.root, "write-token")); err != nil {
		t.Fatal(err)
	}
	f.stays(f.retire("one"), `"local_changes"`, "uncommitted changes")
	f.stays(f.retire("two"), `"not_holder"`)
	f.stays(f.discard(strings.Repeat("0", 64)), `"stale_revision"`, `"field":"discard"`)
	if err := os.Remove(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Fatal(err)
	}

	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	lock := mustLock(t, records, f.handle) // As run does.
	f.stays(f.retire("one"), `"busy"`)
	lock.Close()

	// Without the pull requests, nothing is removed. The fake forge has no
	// answer for another repository.
	old := f.configuration
	f.git("clone", "--quiet", "--bare", "owner/name.git", "owner/other.git")
	f.configuration = strings.Replace(old, `repository = "owner/name"`, `repository = "owner/other"`, 1)
	f.stays(f.retire("one"), `"backend_unavailable"`)
	f.configuration = old

	program := exec.Command("sleep", "60")
	program.Dir = f.dir
	if err := program.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { program.Process.Kill(); program.Wait() }
	defer stop()
	f.stays(f.retire("one"), `"busy"`, "a program uses the files")
	stop()
	f.removed(f.retire("one"), "")
}

func TestRetirePulls(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.published(f.publish("one", f.request()))
	f.stays(f.retire("one"), `"pull_request_open"`)

	// A second pull request from the branch, into another branch, counts too.
	f.pulls = append(f.pulls, fakePull{branch: f.handle, head: f.remote(), base: "release"})
	f.pulls[0].closed, f.pulls[0].head = true, f.remote()
	f.stays(f.retire("one"), `"pull_request_open"`)
	f.pulls = f.pulls[:1]
	f.pulls[0].closed = false

	// The pull request counts also after the target branch changed.
	f.git("-C", "owner/name.git", "branch", "next", "main")
	old := f.configuration
	f.configuration += "target_branch = \"next\"\n"
	f.stays(f.retire("one"), `"pull_request_open"`)
	f.configuration = old

	f.pulls[0].closed = true
	f.pulls[0].head = f.remote()
	head := f.remote()
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
	if got := f.remote(); got != head {
		t.Error("the remote branch:", got, head)
	}
}

// retire settles an unfinished publication as publish does.
func TestRetireUnfinished(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.stop("pushed", f.request())
	f.pulls = nil
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
}

func TestRetireOnlyLocal(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.refusePush = true
	want(t, f.publish("one", f.request()), `"uncertain"`)
	f.stays(f.retire("one"), `"unresolved"`, "publish with empty paths", "retire with discard")
}

// An interrupted refresh gets its own answer, not the one of a publication.
func TestRetireInterruptedRefresh(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	path := filepath.Join(f.state, "workspaces", f.handle+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	merge := `"merge":{"head":"` + f.base + `","commit":"` + f.base + `","base":"` + f.base + `"},"principal":`
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), `"principal":`, merge, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, got := range []string{f.retire("one"), f.discard(strings.Repeat("0", 64))} {
		f.stays(got, `"unresolved"`, "Only refresh ends it, discard does not.")
		if strings.Contains(got, "publish") {
			t.Error(got)
		}
	}
}

// Git can lose the recorded commit, here without a push of it.
func TestRetireLostCommit(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	r := f.request()
	f.refusePush = true
	want(t, f.publish("one", r), `"uncertain"`)
	commit := f.out("-C", f.dir, "rev-parse", "HEAD")
	f.git("-C", f.dir, "reset", "--quiet", "--mixed", f.base)
	f.git("-C", f.dir, "reflog", "expire", "--expire=now", "--all")
	// The branch of somebody else makes the remote one that must be compared.
	f.git("-C", "seed", "push", "--quiet", filepath.Join(f.root, "owner/name.git"), "main:refs/heads/"+f.handle)
	f.git("--git-dir", filepath.Join(f.state, "clones", "sample.git"), "prune", "--expire=now")
	if exec.Command("git", "-C", f.dir, "cat-file", "-e", commit).Run() == nil {
		t.Fatal("the commit is not lost")
	}

	want(t, f.call(f.loaded(), "one", "claim", `{"handle":"`+f.handle+`"}`), `"outcome":"ok"`, `"unresolved":true`)
	want(t, f.call(f.loaded(), "one", "preview", `{"handle":"`+f.handle+`"}`), `"outcome":"ok"`)
	want(t, f.publish("one", finishing(r)), `"unresolved"`)
	f.stays(f.retire("one"), `"unresolved"`)
}

// The fetch brings back a lost commit that the remote branch has.
func TestRetireLostCommitOnBranch(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.stop("pushed", f.request())
	f.pulls = nil
	commit := f.remote()
	f.git("-C", f.dir, "reset", "--quiet", "--mixed", f.base)
	if err := os.Remove(filepath.Join(f.dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.git("-C", f.dir, "reflog", "expire", "--expire=now", "--all")
	f.git("--git-dir", filepath.Join(f.state, "clones", "sample.git"), "prune", "--expire=now")
	if exec.Command("git", "-C", f.dir, "cat-file", "-e", commit).Run() == nil {
		t.Fatal("the commit is not lost")
	}
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
}

// A pull request that the forge no longer has does not stop a removal.
func TestRetirePullGone(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.published(f.publish("one", f.request()))
	f.pulls = nil
	f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
}

// A commit that HEAD does not have can be named only by the record. So retire does
// not close the record, but publish does.
func TestRetireDroppedCommit(t *testing.T) {
	t.Parallel()
	for name, published := range map[string]bool{"first": false, "after another": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newParallelPublishing(t)
			before, kept := f.base, ""
			if published {
				f.published(f.publish("one", f.request()))
				before, kept = f.remote(), `{"kind":"branch","name":"`+f.handle+`"}`
				f.pulls = nil
				f.put(filepath.Join(f.dir, "a.txt"), "more\n")
			}
			r := f.request()
			f.stop("committed", r)
			f.git("-C", f.dir, "reset", "-q", "--hard", before)
			f.git("-C", f.dir, "reflog", "expire", "--expire=now", "--all")
			f.stays(f.retire("one"), `"unresolved"`, "publish with empty paths")
			f.stays(f.retire("one"), `"unresolved"`)
			f.git("-C", f.dir, "update-ref", "-d", "ORIG_HEAD")
			f.publish("one", finishing(r)) // It closes the record, and can open the pull request again.
			f.pulls = nil
			f.removed(f.retire("one"), kept)
		})
	}
}

func (f *publishing) discard(snapshot string) string {
	f.t.Helper()
	got := f.call(f.loaded(), "one", "retire", `{"handle":"`+f.handle+`","discard":"`+snapshot+`"}`)
	if strings.Contains(got, writeMarker) || strings.Contains(got, marker) || strings.Contains(got, f.root) {
		f.t.Error("the reply shows too much:", got)
	}
	return got
}

func (f *publishing) confirmed() string {
	f.t.Helper()
	got := f.call(f.loaded(), "one", "preview", `{"handle":"`+f.handle+`"}`)
	found := regexp.MustCompile(`"snapshot":"([0-9a-f]+)"`).FindStringSubmatch(got)
	if found == nil {
		f.t.Fatal(got)
	}
	return found[1]
}

// The recorded commit is kept and named, also after a request that was refused,
// and when only the record names it.
func TestRetireDiscardRecorded(t *testing.T) {
	t.Parallel()
	for _, reflog := range []bool{true, false} {
		f := newParallelPublishing(t)
		f.refusePush = true
		want(t, f.publish("one", f.request()), `"uncertain"`)
		commit := f.out("-C", f.dir, "rev-parse", "HEAD")
		f.git("-C", f.dir, "reset", "--quiet", "--soft", f.base)
		if !reflog {
			f.git("-C", f.dir, "reflog", "expire", "--expire=now", "--all")
		}
		f.stays(f.discard(strings.Repeat("0", 64)), `"stale_revision"`)
		want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`, `{"kind":"commit","name":"`+commit+`"}`)
	}
}

func TestRetireDiscard(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.put(filepath.Join(f.dir, "b.txt"), "fine\n")
	// Without a choice about the scan, nothing is archived.
	old := f.configuration
	f.configuration = strings.Replace(old, "secret_scan = \"scan\"\n", "", 1)
	f.stays(f.discard(f.confirmed()), `"backend_unavailable"`, "has no secret_scan")
	f.configuration = old

	f.put(filepath.Join(f.dir, "c.txt"), "secret\n")
	got := f.discard(f.confirmed())
	f.stays(got, `"requirements_not_met"`, `check scan, the secret scan, refused the file \"c.txt\"`)
	if strings.Contains(got, "a.txt") {
		t.Error("another file is named:", got)
	}
	f.put(filepath.Join(f.dir, "c.txt"), "broken\n")
	f.configuration = strings.Replace(old, "secret_scan = \"scan\"", "secret_scan = \"rule\"", 1)
	f.stays(f.discard(f.confirmed()), `"backend_unavailable"`, "check rule, the secret scan, could not run")
	f.configuration = old
	if err := os.Remove(filepath.Join(f.dir, "c.txt")); err != nil {
		t.Fatal(err)
	}

	// A commit that only the workspace has is scanned too.
	f.put(filepath.Join(f.dir, "d.txt"), "secret\n")
	f.git("-C", f.dir, "add", "d.txt")
	f.git("-C", f.dir, "commit", "--quiet", "-m", "own")
	commit := f.out("-C", f.dir, "rev-parse", "HEAD")
	f.git("-C", f.dir, "reset", "--quiet", "--hard", f.base)
	f.put(filepath.Join(f.dir, "a.txt"), "content\n")
	f.stays(f.discard(f.confirmed()), `"requirements_not_met"`, "refused the commit "+commit)

	// An old archive goes, also with a request that discards nothing.
	archives := filepath.Join(f.state, "archives")
	stale := filepath.Join(archives, "archive-"+strings.Repeat("a", 26)+".tar")
	f.put(stale, "")
	past := time.Now().Add(-31 * 24 * time.Hour)
	if err := os.Chtimes(stale, past, past); err != nil {
		t.Fatal(err)
	}
	f.configuration = strings.Replace(old, "secret_scan = \"scan\"", "secret_scan = \"off\"", 1)
	got = f.discard(f.confirmed())
	want(t, got, `"outcome":"ok"`, `"kept":[{"kind":"archive","name":"archive-`)
	if _, err := os.Lstat(f.dir); !os.IsNotExist(err) {
		t.Error("not removed", err)
	}
	found, err := filepath.Glob(filepath.Join(archives, "*"))
	if err != nil || len(found) != 1 || found[0] == stale {
		t.Error(found, err)
	}
}

// A commit made by hand is given up with the snapshot of a preview, and the archive
// has it.
func TestRetireDiscardOtherHead(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]bool{"no publication": false, "on an unfinished one": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newParallelPublishing(t)
			if stop {
				f.stop("committed", f.request())
			}
			f.put(filepath.Join(f.dir, "b.txt"), "mine\n")
			f.git("-C", f.dir, "add", "b.txt")
			f.git("-C", f.dir, "-c", "user.name=a", "-c", "user.email=a@example.invalid", "commit", "--quiet", "-m", "own")
			commit := f.head()
			f.put(filepath.Join(f.dir, "a.txt"), "more\n")
			want(t, f.publish("one", f.request()), `"requirements_not_met"`)
			if f.pushes != 0 {
				t.Error("pushed")
			}
			f.stays(f.retire("one"))
			old := f.confirmed()
			f.git("-C", f.dir, "-c", "user.name=a", "-c", "user.email=a@example.invalid", "commit", "--quiet", "--amend", "-m", "next")
			f.stays(f.discard(old), `"stale_revision"`)
			f.git("-C", f.dir, "reset", "--quiet", "--soft", commit)
			want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`)
			if _, err := os.Lstat(f.dir); !os.IsNotExist(err) {
				t.Error("not removed", err)
			}
			archives, err := filepath.Glob(filepath.Join(f.state, "archives", "*.tar"))
			if err != nil || len(archives) != 1 {
				t.Fatal(archives, err)
			}
			list, err := exec.Command("tar", "-tf", archives[0]).Output()
			if err != nil || !strings.Contains(string(list), "objects/"+commit[:2]+"/"+commit[2:]) {
				t.Errorf("the archive has no %s: %v\n%s", commit, err, list)
			}
			head, err := exec.Command("tar", "-xOf", archives[0], "head").Output()
			if err != nil || strings.TrimSpace(string(head)) != commit {
				t.Errorf("head %s, %v", head, err)
			}
		})
	}
}

// The setting of the repository reaches the removal.
func TestRetireRecreatable(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	if err := os.MkdirAll(filepath.Join(f.dir, "made", "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.put(filepath.Join(f.dir, "made", ".gitignore"), "*\n")
	f.put(filepath.Join(f.dir, "made", "a", "b"), "")
	f.stays(f.discard(f.confirmed()), `"local_changes"`, `ignored files, move or delete them \"made/`, "list them in recreatable")
	f.configuration += "recreatable = [\"made\"]\n"
	want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`)
}

// The work of a nested repository, also its own commits, is in the archive.
func TestRetireDiscardNested(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	nested := filepath.Join(f.dir, "inner")
	f.git("init", "--quiet", nested)
	f.put(filepath.Join(nested, "new.txt"), "nested\n")
	f.git("-C", nested, "add", "new.txt")
	f.git("-C", nested, "commit", "--quiet", "-m", "nested")
	commit := f.out("-C", nested, "rev-parse", "HEAD")
	f.stays(f.retire("one"), `"local_changes"`, "inner/.git")
	want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`)
	found, err := filepath.Glob(filepath.Join(f.state, "archives", "*.tar"))
	if err != nil || len(found) != 1 {
		t.Fatal(found, err)
	}
	names, err := exec.Command("tar", "-tf", found[0]).Output()
	for _, name := range []string{"files/inner/new.txt", "files/inner/.git/HEAD",
		"files/inner/.git/objects/" + commit[:2] + "/" + commit[2:]} {
		if err != nil || !strings.Contains(string(names), name+"\n") {
			t.Error("not in the archive:", name, err)
		}
	}
}

func TestRetireArchiveDays(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	archives := filepath.Join(f.state, "archives")
	if err := os.MkdirAll(archives, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(archives, "archive-"+strings.Repeat("a", 26)+".tar")
	f.put(old, "")
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	// A refused retire removes old archives too.
	f.stays(f.retire("one"), `"local_changes"`)
	if _, err := os.Stat(old); err != nil {
		t.Fatal("removed within the default days:", err)
	}
	f.configuration = strings.Replace(f.configuration, "version = 1\n", "version = 1\narchive_days = 1\n", 1)
	f.stays(f.retire("one"), `"local_changes"`)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("not removed after archive_days:", err)
	}
}

// An interrupted retire on a published workspace refuses all five write
// operations with unresolved (never busy).
func TestInterruptedRetirePublishedWritesUnresolved(t *testing.T) {
	t.Parallel()
	f := newParallelHolding(t)
	req := contract.PublishRequest{Handle: f.handle, Base: f.base, ExpectedTip: f.head, Snapshot: strings.Repeat("a", 64)}
	path := filepath.Join(f.publishing.state, "workspaces", f.handle+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"unresolved":false`) {
		t.Fatalf("unexpected record: %s", raw)
	}
	updated := strings.Replace(string(raw), `"unresolved":false`, `"unresolved":true,"removal":{"kept":[],"root":1}`, 1)
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := map[string]func() string{
		"publish": func() string { return f.publish("one", req) },
		"refresh": func() string { return f.refresh() },
		"resolve": func() string {
			return f.call(f.loaded(), "one", "resolve", `{"handle":"`+f.handle+`","step":"abort"}`)
		},
		"hold": func() string {
			return f.call(f.loaded(), "one", "hold", `{"handle":"`+f.handle+`","head":"`+f.head+`"}`)
		},
		"release_hold": func() string {
			return f.call(f.loaded(), "one", "release_hold", `{"handle":"`+f.handle+`","head":"`+f.head+`","hold":1}`)
		},
	}
	for name, fn := range calls {
		got := fn()
		if !strings.Contains(got, `"outcome":"refused"`) || !strings.Contains(got, `"reason":"unresolved"`) {
			t.Errorf("%s: got %s, want refused unresolved", name, got)
		}
		if strings.Contains(got, `"busy"`) {
			t.Errorf("%s: unexpectedly busy: %s", name, got)
		}
	}
}

func TestRetireInUseHidesProcPath(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := withHooks(t.Context(), hooks{diagnostics: &buf})

	res := retiredCtx(ctx, contract.Retired{}, workspace.ErrInUse)
	if res.Outcome != contract.Refused || res.Reason != contract.Busy || res.Problems == nil ||
		len(*res.Problems) != 1 || (*res.Problems)[0].Message != workspace.ErrInUse.Error() {
		t.Fatalf("direct ErrInUse: got %+v", res)
	}
	if buf.Len() != 0 {
		t.Fatalf("direct ErrInUse wrote diagnostics: %q", buf.String())
	}

	wrapped := fmt.Errorf("%w: %w: /proc/12345/fd/9: invalid argument", workspace.ErrInUse, workspace.ErrUseUnknown)
	res = retiredCtx(ctx, contract.Retired{}, wrapped)
	if res.Outcome != contract.Refused || res.Reason != contract.Busy || res.Problems == nil ||
		len(*res.Problems) != 1 || (*res.Problems)[0].Message != workspace.ErrUseUnknown.Error() {
		t.Fatalf("wrapped ErrInUse: got %+v", res)
	}
	if strings.Contains((*res.Problems)[0].Message, "/proc/") {
		t.Fatalf("response leaked /proc path: %+v", res)
	}
	if !strings.Contains(buf.String(), "/proc/12345/fd/9") {
		t.Fatalf("diagnostics missing detail: %q", buf.String())
	}
}

func TestRetireRefusalsBeforePrepare(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		session string
		want    string
		setup   func(t *testing.T, f *publishing) func()
	}{
		{
			name:    "busy",
			session: "one",
			want:    `"busy"`,
			setup: func(t *testing.T, f *publishing) func() {
				records, err := store.Open(f.state, "workspaces")
				if err != nil {
					t.Fatal(err)
				}
				lock := mustLock(t, records, f.handle)
				return func() { lock.Close(); records.Close() }
			},
		},
		{
			name:    "not_holder",
			session: "two",
			want:    `"not_holder"`,
			setup:   func(*testing.T, *publishing) func() { return func() {} },
		},
		{
			name:    "unresolved",
			session: "one",
			want:    `"unresolved"`,
			setup: func(t *testing.T, f *publishing) func() {
				path := filepath.Join(f.state, "workspaces", f.handle+".json")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				merge := `"merge":{"head":"` + f.base + `","commit":"` + f.base + `","base":"` + f.base + `"},"principal":`
				if err := os.WriteFile(path, []byte(strings.Replace(string(raw), `"principal":`, merge, 1)), 0o600); err != nil {
					t.Fatal(err)
				}
				return func() {}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newParallelPublishing(t)
			archives := filepath.Join(f.state, "archives")
			if err := os.MkdirAll(archives, 0o700); err != nil {
				t.Fatal(err)
			}
			expired := filepath.Join(archives, "archive-"+strings.Repeat("a", 26)+".tar")
			f.put(expired, "")
			past := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(expired, past, past); err != nil {
				t.Fatal(err)
			}
			f.configuration = strings.Replace(f.configuration, "version = 1\n", "version = 1\narchive_days = 1\n", 1)
			f.configuration = strings.Replace(f.configuration, "secret_scan = \"scan\"\n", "", 1)
			f.configuration = strings.Replace(f.configuration, "%TOKEN%", `{ file = "`+filepath.Join(f.root, "missing-read-token")+`" }`, 1)
			if err := os.Remove(filepath.Join(f.root, "write-token")); err != nil {
				t.Fatal(err)
			}
			cleanup := tc.setup(t, f)
			defer cleanup()
			got := f.call(f.loaded(), tc.session, "retire", `{"handle":"`+f.handle+`","discard":"`+strings.Repeat("0", 64)+`"}`)
			want(t, got, `"outcome":"refused"`, tc.want)
			if _, err := os.Stat(expired); err != nil {
				t.Fatalf("expired archive was removed on %s refusal: %v", tc.name, err)
			}
		})
	}
}

func TestRetireLandedBranchLazyWriteToken(t *testing.T) {
	t.Parallel()
	t.Run("no own commits", func(t *testing.T) {
		t.Parallel()
		f := newParallelPublishing(t)
		f.configuration += "delete_landed_branch = true\n"
		if err := os.Remove(filepath.Join(f.root, "write-token")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(f.dir, "a.txt")); err != nil {
			t.Fatal(err)
		}
		f.removed(f.retire("one"), "")
	})
	t.Run("unlanded", func(t *testing.T) {
		t.Parallel()
		f := newParallelPublishing(t)
		f.configuration += "delete_landed_branch = true\n"
		f.published(f.publish("one", f.request()))
		f.pulls[0].closed, f.pulls[0].head = true, f.remote()
		if err := os.Remove(filepath.Join(f.root, "write-token")); err != nil {
			t.Fatal(err)
		}
		f.removed(f.retire("one"), `{"kind":"branch","name":"`+f.handle+`"}`)
		if f.remote() == "" {
			t.Error("branch was deleted")
		}
	})
	t.Run("discard", func(t *testing.T) {
		t.Parallel()
		f := newParallelPublishing(t)
		f.configuration += "delete_landed_branch = true\n"
		if err := os.Remove(filepath.Join(f.root, "write-token")); err != nil {
			t.Fatal(err)
		}
		f.put(filepath.Join(f.dir, "b.txt"), "local\n")
		want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`)
	})
}
