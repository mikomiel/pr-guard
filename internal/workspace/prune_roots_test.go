//go:build linux || darwin

package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

type pruneFixture struct {
	*forgeFixture
	now                                                     time.Time
	tip, wt, cBase                                          string
	repo                                                    gitcmd.Repo
	records                                                 *store.Dir
	origHead, bisectHead, wtRef, bisectRef, rewRef, logOnly string
}

func newPruneFixture(t *testing.T, beforeExpire func(*pruneFixture)) *pruneFixture {
	t.Helper()
	f := newForge(t)
	tip, wt := f.output(f.seed, "rev-parse", "main"), filepath.Join(filepath.Dir(f.state), "wt")
	repo := f.want(tip)
	f.plain(repo.Dir, "worktree", "add", "--quiet", "--detach", wt, tip)
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	t.Cleanup(func() { records.Close() })
	p := &pruneFixture{forgeFixture: f, now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), tip: tip, wt: wt, repo: repo, records: records}
	p.cBase = p.commit(wt, "f", "base\n")
	p.origHead, p.bisectHead, p.wtRef, p.bisectRef, p.rewRef = p.mk(wt, "f", "oh"), p.mk(wt, "f", "bh"), p.mk(wt, "f", "wr"), p.mk(wt, "f", "br"), p.mk(wt, "f", "rr")
	if beforeExpire != nil {
		beforeExpire(p)
	}
	p.plain(wt, "reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all")
	p.logOnly = p.mk(wt, "f", "log-only")
	for ref, id := range map[string]string{"ORIG_HEAD": p.origHead, "BISECT_HEAD": p.bisectHead, "refs/worktree/saved": p.wtRef, "refs/bisect/good": p.bisectRef, "refs/rewritten/r1": p.rewRef} {
		p.plain(wt, "update-ref", ref, id)
	}
	return p
}

func (p *pruneFixture) commit(dir, name, content string) string {
	p.do(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	p.plain(dir, "add", name)
	p.plain(dir, "commit", "--quiet", "-m", content)
	return p.output(dir, "rev-parse", "HEAD")
}

func (p *pruneFixture) mk(dir, file, msg string) string {
	c := p.commit(dir, file, msg+"\n")
	p.plain(dir, "reset", "--quiet", "--hard", p.cBase)
	return c
}

func (p *pruneFixture) put(h string, r record) {
	l, err := p.records.Lock(h)
	p.do(err)
	defer l.Close()
	p.do(l.Write(recordVersion, r))
}

func TestCollectPruneRoots(t *testing.T) {
	empty := newForge(t)
	fail := func(name, state, alias, dir string) {
		t.Helper()
		_, _, err := collectPruneRoots(state, alias, dir)
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		for _, s := range []string{testToken, testHeader, "127.0.0.1", filepath.Dir(state)} {
			if strings.Contains(err.Error(), s) {
				t.Fatalf("%s leaks private text: %v", name, err)
			}
		}
	}
	fail("invalid alias", empty.state, "../bad", filepath.Join(empty.state, "clones", "bad.git"))
	if roots, busy, err := collectPruneRoots(empty.state, "sample", filepath.Join(empty.state, "clones", "sample.git")); err != nil || busy || len(roots) != 0 {
		t.Fatalf("empty state: roots=%v busy=%v err=%v", roots, busy, err)
	}
	if _, err := os.Lstat(filepath.Join(empty.state, recordKind)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("workspaces dir created: %v", err)
	}
	var ids [12]string
	var otherRepoID, remOrig, wtRem string
	f := newPruneFixture(t, func(p *pruneFixture) {
		wtRem = filepath.Join(filepath.Dir(p.state), "wt-rem")
		p.plain(p.repo.Dir, "worktree", "add", "--quiet", "--detach", wtRem, p.tip)
		for i := range ids {
			ids[i] = p.mk(p.wt, "f", "rec-"+string(rune('a'+i)))
		}
		otherRepoID = p.mk(p.wt, "f", "other-repo")
		remOrig = p.commit(wtRem, "f", "ro\n")
		p.plain(wtRem, "reset", "--quiet", "--hard", p.tip)
		p.plain(wtRem, "reflog", "expire", "--expire=now", "--all")
	})
	f.plain(wtRem, "update-ref", "ORIG_HEAD", remOrig)
	f.do(os.Rename(filepath.Join(f.repo.Dir, "worktrees", "wt-rem"), filepath.Join(f.repo.Dir, "worktrees", "wt-rem.removing")))
	req := contract.PublishRequest{Snapshot: "s", ExpectedTip: contract.TipAbsent}
	f.put("work-agent", record{Principal: "agent", Repository: "sample", Base: f.tip, Created: f.now, Unpushed: ids[0], Refreshed: ids[1], PullRequest: 1, Head: ids[2],
		Publication: &Pending{Request: req, Parent: ids[3], Commit: ids[4], Previous: &Pending{Request: req, Parent: ids[5], Commit: ids[6]}}})
	f.put("work-other", record{Principal: "other", Repository: "sample", Base: f.tip, Created: f.now,
		Merge: &Merging{Head: ids[7], Base: ids[8], Tree: ids[9], Conflicts: []string{"f"}, Held: true,
			Next: &Merging{Head: ids[7], Base: ids[8], Tree: ids[9], Conflicts: []string{"f"}, Held: true, Saved: ids[10], Carried: ids[11]}}})
	f.put("work-foreign-repo", record{Principal: "agent", Repository: "other-repo", Base: f.tip, Created: f.now, Refreshed: otherRepoID})
	roots, busy, err := collectPruneRoots(f.state, "sample", f.repo.Dir)
	if err != nil || busy {
		t.Fatalf("collectPruneRoots: busy=%v err=%v", busy, err)
	}
	for _, want := range slices.Concat(ids[:], []string{f.tip, f.cBase, f.origHead, f.bisectHead, f.wtRef, f.bisectRef, f.rewRef, remOrig, f.logOnly}) {
		if !slices.Contains(roots, want) {
			t.Errorf("missing root %s", want)
		}
	}
	if slices.Contains(roots, otherRepoID) {
		t.Errorf("included other-repo root %s", otherRepoID)
	}
	corrupt := filepath.Join(f.state, recordKind, "corrupt.json")
	f.do(os.WriteFile(corrupt, []byte("{bad"), 0o600))
	fail("corrupt record", f.state, "sample", f.repo.Dir)
	f.do(os.Remove(corrupt))
	wtAdmin, origPath := filepath.Join(f.repo.Dir, "worktrees", "wt"), filepath.Join(f.repo.Dir, "worktrees", "wt", "ORIG_HEAD")
	origSaved, err := os.ReadFile(origPath)
	f.do(err)
	for name, fn := range map[string]func(){"invalid ORIG_HEAD": func() { f.do(os.WriteFile(origPath, []byte("bad\n"), 0o600)) }, "symlink ORIG_HEAD": func() { f.do(os.Remove(origPath)); f.do(os.Symlink(filepath.Join(f.repo.Dir, "HEAD"), origPath)) }} {
		fn()
		fail(name, f.state, "sample", f.repo.Dir)
		f.do(os.Remove(origPath))
		f.do(os.WriteFile(origPath, origSaved, 0o600))
	}
	gBase, upstream := f.commit(f.wt, "g", "g-base\n"), f.commit(f.wt, "f", "upstream\n")
	f.plain(f.wt, "reset", "--quiet", "--hard", gBase)
	f.commit(f.wt, "f", "local\n")
	f.do(os.WriteFile(filepath.Join(f.wt, "g"), []byte("dirty-autostash\n"), 0o600))
	_ = f.command(f.wt, "rebase", "--autostash", upstream).Run()
	if _, err := os.Stat(filepath.Join(wtAdmin, "rebase-merge", "autostash")); err != nil {
		t.Fatalf("expected rebase-merge/autostash: %v", err)
	}
	if _, busy, err := collectPruneRoots(f.state, "sample", f.repo.Dir); err != nil || !busy {
		t.Fatalf("rebase --autostash: busy=%v err=%v", busy, err)
	}
	f.plain(f.wt, "rebase", "--abort")
	if got, err := os.ReadFile(filepath.Join(f.wt, "g")); err != nil || string(got) != "dirty-autostash\n" {
		t.Fatalf("autostash lost: %q %v", got, err)
	}
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "sequencer"} {
		mp := filepath.Join(wtAdmin, marker)
		f.do(os.WriteFile(mp, []byte(f.cBase+"\n"), 0o600))
		if _, busy, err := collectPruneRoots(f.state, "sample", f.repo.Dir); err != nil || !busy {
			t.Errorf("%s: busy=%v err=%v", marker, busy, err)
		}
		if marker == "MERGE_HEAD" {
			sym := filepath.Join(f.repo.Dir, "worktrees", "evil")
			f.do(os.Symlink(wtAdmin, sym))
			fail("symlinked sibling", f.state, "sample", f.repo.Dir)
			f.do(os.Remove(sym))
			zBad, zOrig := filepath.Join(filepath.Dir(f.state), "z-bad"), filepath.Join(f.repo.Dir, "worktrees", "z-bad", "ORIG_HEAD")
			f.plain(f.repo.Dir, "worktree", "add", "--quiet", "--detach", zBad, f.tip)
			_ = os.Remove(zOrig)
			f.do(os.Symlink(filepath.Join(f.repo.Dir, "HEAD"), zOrig))
			fail("bad ORIG_HEAD in later sibling", f.state, "sample", f.repo.Dir)
			f.do(os.Remove(zOrig))
			f.plain(f.repo.Dir, "worktree", "remove", "--force", zBad)
		}
		f.do(os.Remove(mp))
	}
	// Merging.valid() omits Tree when Commit is set; add must still reject it.
	f.put("work-bad-tree", record{Principal: "agent", Repository: "sample", Base: f.tip, Created: f.now,
		Merge: &Merging{Head: f.tip, Commit: f.cBase, Base: f.tip, Tree: "not-an-oid"}})
	mp := filepath.Join(wtAdmin, "MERGE_HEAD")
	f.do(os.WriteFile(mp, []byte(f.cBase+"\n"), 0o600))
	fail("invalid Merge.Tree without cloneDir", f.state, "sample", filepath.Join(f.state, "clones", "missing.git"))
	fail("invalid Merge.Tree while inProgress", f.state, "sample", f.repo.Dir)
	f.do(os.Remove(mp))
}
