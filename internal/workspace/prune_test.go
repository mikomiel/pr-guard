//go:build linux || darwin

package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/store"
)

func TestPruneClone(t *testing.T) {
	expect := func(f *forgeFixture, name, alias string, d time.Duration, wantOK bool, wantErr error) {
		t.Helper()
		ok, err := PruneClone(t.Context(), f.git, f.state, alias, d)
		if ok != wantOK || (wantErr != nil && !errors.Is(err, wantErr)) || (wantErr == nil && err != nil) || (err != nil && strings.Contains(err.Error(), f.state)) {
			t.Fatalf("%s: ok=%v err=%v", name, ok, err)
		}
	}
	empty := newForge(t)
	expect(empty, "missing clones", "sample", DefaultClonePruneInterval, false, nil)
	expect(empty, "invalid alias", "../bad", 0, false, errClone)
	var refreshed, pubParent, pubCommit, mergeTree, oldMergeTree string
	f := newPruneFixture(t, func(p *pruneFixture) {
		refreshed, pubParent, pubCommit, mergeTree = p.mk(p.wt, "f", "ref"), p.mk(p.wt, "f", "pp"), p.mk(p.wt, "f", "pc"), p.mk(p.wt, "f", "mt")
		oldMergeTree = p.output(p.repo.Dir, "merge-tree", "--write-tree", p.mk(p.wt, "ma", "a"), p.mk(p.wt, "mb", "b"))
	})
	now, prevNow := f.now, pruneNow
	pruneNow = func() time.Time { return now }
	t.Cleanup(func() { pruneNow = prevNow })
	pipe := func(stdin string, args ...string) string {
		c := f.command(f.repo.Dir, args...)
		c.Stdin = strings.NewReader(stdin)
		b, err := c.Output()
		f.do(err)
		return strings.TrimSpace(string(b))
	}
	oldPacked := f.output(f.repo.Dir, "commit-tree", pipe("100644 blob "+pipe("old-packed\n", "hash-object", "-w", "--stdin")+"\tp.txt\n", "mktree"), "-m", "old")
	f.plain(f.repo.Dir, "update-ref", "refs/tmp/old-pack", oldPacked)
	f.plain(f.repo.Dir, "repack", "-a", "-d", "-q")
	f.plain(f.repo.Dir, "update-ref", "-d", "refs/tmp/old-pack")
	f.do(os.WriteFile(filepath.Join(f.wt, "staged.txt"), []byte("staged\n"), 0o600))
	f.plain(f.wt, "add", "staged.txt")
	stagedBlob := f.output(f.wt, "rev-parse", ":staged.txt")
	f.put("work-a", record{Principal: "agent", Repository: "sample", Base: f.tip, Created: now, Refreshed: refreshed,
		Publication: &Pending{Request: contract.PublishRequest{Snapshot: "s", ExpectedTip: contract.TipAbsent}, Parent: pubParent, Commit: pubCommit}})
	f.put("work-b", record{Principal: "other", Repository: "sample", Base: f.tip, Created: now,
		Merge: &Merging{Head: f.cBase, Base: f.tip, Tree: mergeTree, Conflicts: []string{"f"}, Held: true}})
	old := time.Now().Add(-72 * time.Hour)
	f.do(filepath.WalkDir(filepath.Join(f.repo.Dir, "objects"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, old, old)
	}))
	freshBlob := pipe("fresh-loose\n", "hash-object", "-w", "--stdin")
	f.do(os.WriteFile(f.log, nil, 0o600))
	expect(f.forgeFixture, "first prune", "sample", DefaultClonePruneInterval, true, nil)
	for _, id := range []string{f.tip, f.cBase, f.logOnly, stagedBlob, freshBlob, refreshed, pubParent, pubCommit, mergeTree, f.origHead, f.bisectHead, f.wtRef, f.bisectRef, f.rewRef} {
		f.do(f.command(f.repo.Dir, "cat-file", "-e", id).Run())
	}
	for _, id := range []string{oldMergeTree, oldPacked} {
		if f.command(f.repo.Dir, "cat-file", "-e", id).Run() == nil {
			t.Errorf("survived %s", id)
		}
	}
	if refs := f.output(f.repo.Dir, "for-each-ref", pruneRefs); refs != "" {
		t.Errorf("stale prune refs: %q", refs)
	}
	logged, err := os.ReadFile(f.log)
	f.do(err)
	if !strings.Contains(string(logged), " repack ") || !strings.Contains(string(logged), " prune ") {
		t.Fatalf("missing repack/prune: %q", logged)
	}
	for line := range strings.Lines(string(logged)) {
		if !strings.Contains(line, " config --file ") && !strings.HasSuffix(line, " keeps\n") {
			t.Errorf("unlocked git: %q", line)
		}
	}
	now = now.Add(time.Hour)
	expect(f.forgeFixture, "within interval", "sample", DefaultClonePruneInterval, false, nil)
	now = now.Add(-2 * time.Hour)
	expect(f.forgeFixture, "backwards clock", "sample", DefaultClonePruneInterval, true, nil)
	clones, err := store.OpenExisting(f.state, "clones")
	f.do(err)
	defer clones.Close()
	held, err := clones.Lock("sample")
	f.do(err)
	expect(f.forgeFixture, "busy lock", "sample", 0, false, store.ErrBusy)
	held.Close()
	for _, tc := range [][3]string{{filepath.Join(f.state, recordKind, "corrupt.json"), "{bad", "cannot use a record"}, {filepath.Join(f.repo.Dir, "worktrees", "wt", "ORIG_HEAD"), "bad\n", errClone.Error()}} {
		f.do(os.WriteFile(tc[0], []byte(tc[1]), 0o600))
		if ok, err := PruneClone(t.Context(), f.git, f.state, "sample", 0); err == nil || ok || !strings.Contains(err.Error(), tc[2]) || strings.Contains(err.Error(), f.state) {
			t.Fatalf("%s: ok=%v err=%v", filepath.Base(tc[0]), ok, err)
		}
		f.do(os.Remove(tc[0]))
	}
	// Stale prune ref lock is recovered; symlinked lock or dir fails closed.
	pruneDir := filepath.Join(f.repo.Dir, "refs", "pr-guard", "prune")
	f.do(os.MkdirAll(pruneDir, 0o700))
	f.plain(f.repo.Dir, "update-ref", pruneRefs+"/"+f.tip, f.tip)
	staleLock := filepath.Join(pruneDir, f.tip+".lock")
	f.do(os.WriteFile(staleLock, nil, 0o600))
	expect(f.forgeFixture, "stale lock", "sample", 0, true, nil)
	if _, err := os.Lstat(staleLock); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stale lock remained: %v", err)
	}
	if refs := f.output(f.repo.Dir, "for-each-ref", pruneRefs); refs != "" {
		t.Fatalf("stale ref remained: %q", refs)
	}
	f.do(os.MkdirAll(pruneDir, 0o700))
	symLock := filepath.Join(pruneDir, "bad.lock")
	f.do(os.Symlink(filepath.Join(f.repo.Dir, "HEAD"), symLock))
	expect(f.forgeFixture, "symlink lock", "sample", 0, false, errClone)
	f.do(os.RemoveAll(pruneDir))
	f.do(os.Symlink(filepath.Join(f.repo.Dir, "worktrees"), pruneDir))
	expect(f.forgeFixture, "symlink prune dir", "sample", 0, false, errClone)
	f.do(os.Remove(pruneDir))
}
