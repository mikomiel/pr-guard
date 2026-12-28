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
	"github.com/mikomiel/pr-guard/internal/store"
)

func TestCollectPruneRoots(t *testing.T) {
	f := newForge(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	noPrivate := func(err error) {
		t.Helper()
		for _, s := range []string{testToken, testHeader, "127.0.0.1", filepath.Dir(f.state)} {
			if strings.Contains(err.Error(), s) {
				t.Fatalf("error leaks private text: %v", err)
			}
		}
	}
	if _, _, err := collectPruneRoots(f.state, "../bad", filepath.Join(f.state, "clones", "bad.git")); err == nil {
		t.Fatal("expected invalid alias error")
	} else {
		noPrivate(err)
	}
	if roots, busy, err := collectPruneRoots(f.state, "sample", filepath.Join(f.state, "clones", "sample.git")); err != nil || busy || len(roots) != 0 {
		t.Fatalf("empty state: roots=%v busy=%v err=%v", roots, busy, err)
	}
	if _, err := os.Lstat(filepath.Join(f.state, recordKind)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("workspaces dir created: %v", err)
	}

	tip := f.output(f.seed, "rev-parse", "main")
	repo := f.want(tip)
	wt, wtRem := filepath.Join(filepath.Dir(f.state), "wt"), filepath.Join(filepath.Dir(f.state), "wt-rem")
	f.plain(repo.Dir, "worktree", "add", "--quiet", "--detach", wt, tip)
	f.plain(repo.Dir, "worktree", "add", "--quiet", "--detach", wtRem, tip)
	commit := func(dir, name, content string) string {
		f.do(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
		f.plain(dir, "add", name)
		f.plain(dir, "commit", "--quiet", "-m", content)
		return f.output(dir, "rev-parse", "HEAD")
	}
	cBase := commit(wt, "f", "base\n")
	mk := func(dir, msg string) string {
		c := commit(dir, "f", msg+"\n")
		f.plain(dir, "reset", "--quiet", "--hard", cBase)
		return c
	}
	var ids [12]string
	for i := range ids {
		ids[i] = mk(wt, "rec-"+string(rune('a'+i)))
	}
	otherRepoID := mk(wt, "other-repo")
	origHead, bisectHead, wtRef, bisectRef, rewRef := mk(wt, "oh"), mk(wt, "bh"), mk(wt, "wr"), mk(wt, "br"), mk(wt, "rr")
	remOrig := mk(wtRem, "ro")
	f.plain(wt, "reflog", "expire", "--expire=now", "--all")
	f.plain(wtRem, "reflog", "expire", "--expire=now", "--all")
	logOnly := mk(wt, "log-only")
	f.plain(wt, "update-ref", "ORIG_HEAD", origHead)
	f.plain(wt, "update-ref", "BISECT_HEAD", bisectHead)
	f.plain(wt, "update-ref", "refs/worktree/saved", wtRef)
	f.plain(wt, "update-ref", "refs/bisect/good", bisectRef)
	f.plain(wt, "update-ref", "refs/rewritten/r1", rewRef)
	f.plain(wtRem, "update-ref", "ORIG_HEAD", remOrig)
	f.do(os.Rename(filepath.Join(repo.Dir, "worktrees", "wt-rem"), filepath.Join(repo.Dir, "worktrees", "wt-rem.removing")))

	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	put := func(h string, r record) {
		l, err := records.Lock(h)
		f.do(err)
		defer l.Close()
		f.do(l.Write(recordVersion, r))
	}
	req := contract.PublishRequest{Snapshot: "s", ExpectedTip: contract.TipAbsent}
	put("work-agent", record{
		Principal: "agent", Repository: "sample", Base: tip, Created: now,
		Unpushed: ids[0], Refreshed: ids[1], PullRequest: 1, Head: ids[2],
		Publication: &Pending{Request: req, Parent: ids[3], Commit: ids[4], Previous: &Pending{Request: req, Parent: ids[5], Commit: ids[6]}},
	})
	put("work-other", record{
		Principal: "other", Repository: "sample", Base: tip, Created: now,
		Merge: &Merging{Head: ids[7], Base: ids[8], Tree: ids[9], Conflicts: []string{"f"}, Held: true,
			Next: &Merging{Head: ids[7], Base: ids[8], Tree: ids[9], Conflicts: []string{"f"}, Held: true, Saved: ids[10], Carried: ids[11]}},
	})
	put("work-foreign-repo", record{Principal: "agent", Repository: "other-repo", Base: tip, Created: now, Refreshed: otherRepoID})

	roots, busy, err := collectPruneRoots(f.state, "sample", repo.Dir)
	if err != nil || busy {
		t.Fatalf("collectPruneRoots: busy=%v err=%v", busy, err)
	}
	for _, want := range slices.Concat(ids[:], []string{tip, cBase, origHead, bisectHead, wtRef, bisectRef, rewRef, remOrig, logOnly}) {
		if !slices.Contains(roots, want) {
			t.Errorf("missing root %s", want)
		}
	}
	if slices.Contains(roots, otherRepoID) {
		t.Errorf("included other-repo root %s", otherRepoID)
	}

	// Corrupt record and tampered ORIG_HEAD fail closed.
	corrupt := filepath.Join(f.state, recordKind, "corrupt.json")
	f.do(os.WriteFile(corrupt, []byte("{bad"), 0o600))
	if _, _, err := collectPruneRoots(f.state, "sample", repo.Dir); err == nil {
		t.Fatal("expected corrupt record error")
	} else {
		noPrivate(err)
	}
	f.do(os.Remove(corrupt))

	wtAdmin := filepath.Join(repo.Dir, "worktrees", "wt")
	origPath := filepath.Join(wtAdmin, "ORIG_HEAD")
	origSaved, err := os.ReadFile(origPath)
	f.do(err)
	for name, fn := range map[string]func(){
		"invalid": func() { f.do(os.WriteFile(origPath, []byte("bad\n"), 0o600)) },
		"symlink": func() { f.do(os.Remove(origPath)); f.do(os.Symlink(filepath.Join(repo.Dir, "HEAD"), origPath)) },
	} {
		fn()
		if _, _, err := collectPruneRoots(f.state, "sample", repo.Dir); err == nil {
			t.Fatalf("%s ORIG_HEAD: expected error", name)
		} else {
			noPrivate(err)
		}
		f.do(os.Remove(origPath))
		f.do(os.WriteFile(origPath, origSaved, 0o600))
	}

	// Unfinished rebase --autostash sets inProgress and preserves dirty edits on abort.
	gBase := commit(wt, "g", "g-base\n")
	upstream := commit(wt, "f", "upstream\n")
	f.plain(wt, "reset", "--quiet", "--hard", gBase)
	commit(wt, "f", "local\n")
	f.do(os.WriteFile(filepath.Join(wt, "g"), []byte("dirty-autostash\n"), 0o600))
	_ = f.command(wt, "rebase", "--autostash", upstream).Run()
	if _, err := os.Stat(filepath.Join(wtAdmin, "rebase-merge", "autostash")); err != nil {
		t.Fatalf("expected rebase-merge/autostash: %v", err)
	}
	if _, busy, err := collectPruneRoots(f.state, "sample", repo.Dir); err != nil || !busy {
		t.Fatalf("rebase --autostash: busy=%v err=%v", busy, err)
	}
	f.plain(wt, "rebase", "--abort")
	if got, err := os.ReadFile(filepath.Join(wt, "g")); err != nil || string(got) != "dirty-autostash\n" {
		t.Fatalf("autostash lost: %q %v", got, err)
	}

	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "sequencer"} {
		mp := filepath.Join(wtAdmin, marker)
		f.do(os.WriteFile(mp, []byte(cBase+"\n"), 0o600))
		if _, busy, err := collectPruneRoots(f.state, "sample", repo.Dir); err != nil || !busy {
			t.Errorf("%s: busy=%v err=%v", marker, busy, err)
		}
		if marker == "MERGE_HEAD" {
			sym := filepath.Join(repo.Dir, "worktrees", "evil")
			f.do(os.Symlink(wtAdmin, sym))
			if _, _, err := collectPruneRoots(f.state, "sample", repo.Dir); err == nil {
				t.Error("expected symlinked sibling worktree to fail closed while inProgress")
			} else {
				noPrivate(err)
			}
			f.do(os.Remove(sym))
		}
		f.do(os.Remove(mp))
	}
}
