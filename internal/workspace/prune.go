package workspace

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

// DefaultClonePruneInterval is the minimum interval between prunes of a clone.
const DefaultClonePruneInterval, cloneStateVersion, pruneRefs = 24 * time.Hour, 1, "refs/pr-guard/prune"

type cloneState struct {
	PrunedAt time.Time `json:"pruned_at,omitzero"`
}

var pruneExpire, pruneNow = "24.hours.ago", time.Now // Tests replace these.

// PruneClone repacks and prunes unreachable objects older than pruneExpire in
// alias's bare clone when minInterval has elapsed. It returns (false, nil) if
// absent, not due, or any worktree is busy, and store.ErrBusy if locked.
func PruneClone(ctx context.Context, git *gitcmd.Runner, stateDir, alias string, minInterval time.Duration) (bool, error) {
	if git == nil || !contract.IsAlias(alias) {
		return false, errClone
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	clones, err := store.OpenExisting(stateDir, "clones")
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, unavailable(err)
	}
	defer clones.Close()
	final := filepath.Join(stateDir, "clones", alias+".git")
	ready := func() (time.Time, bool, error) {
		if info, err := os.Lstat(final); errors.Is(err, fs.ErrNotExist) {
			return time.Time{}, false, nil
		} else if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return time.Time{}, false, errClone
		}
		now := getPruneNow(ctx).UTC()
		var st cloneState
		if err := clones.Read(alias, cloneStateVersion, &st); errors.Is(err, fs.ErrNotExist) {
			return now, true, nil
		} else if err != nil {
			return time.Time{}, false, unavailable(err)
		}
		return now, minInterval <= 0 || st.PrunedAt.IsZero() || st.PrunedAt.After(now) || now.Sub(st.PrunedAt) >= minInterval, nil
	}
	if _, due, err := ready(); !due || err != nil {
		return false, err
	}
	lock, err := clones.Lock(alias)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	now, due, err := ready()
	if !due || err != nil {
		return false, err
	}
	roots, inProgress, err := collectPruneRoots(stateDir, alias, final)
	if err != nil || inProgress {
		return false, err
	}
	run := func(rctx context.Context, stdin []byte, args ...string) ([]byte, error) {
		out, err := git.Run(rctx, gitcmd.Command{Repo: gitcmd.Repo{Dir: final}, Keep: lock.File(), Stdin: stdin, Args: args})
		if err != nil {
			return nil, Hide(rctx, errClone, err)
		}
		return out, nil
	}
	if err := clearPruneLocks(final); err != nil {
		return false, err
	}
	if err := clearPruneRefs(ctx, run); err != nil {
		return false, err
	}
	existing, err := existingObjects(ctx, run, roots)
	if err != nil {
		return false, err
	}
	cleared := len(existing) == 0
	if !cleared {
		var buf strings.Builder
		for _, oid := range existing {
			buf.WriteString("update " + pruneRefs + "/" + oid + " " + oid + "\n")
		}
		defer func() {
			if !cleared {
				cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				_ = clearPruneRefs(cctx, run) // Best-effort; next run clears leftovers.
			}
		}()
		if _, err := run(ctx, []byte(buf.String()), "update-ref", "--stdin"); err != nil {
			return false, err
		}
	}
	expire := getPruneExpire(ctx)
	for _, args := range [][]string{{"repack", "-A", "-d", "-l", "-n", "-q", "--unpack-unreachable=" + expire}, {"prune", "--expire=" + expire}} {
		if _, err := run(ctx, nil, args...); err != nil {
			return false, err
		}
	}
	if !cleared {
		if err := clearPruneRefs(ctx, run); err != nil {
			return false, err
		}
		cleared = true
	}
	if err := lock.Write(cloneStateVersion, cloneState{PrunedAt: now}); err != nil {
		return false, unavailable(err)
	}
	return true, nil
}

func clearPruneLocks(cloneDir string) error {
	root, err := os.OpenRoot(cloneDir)
	if err != nil {
		return errClone
	}
	defer root.Close()
	sub := root
	for part := range strings.SplitSeq(pruneRefs, "/") {
		next, err := openSubdir(sub, part)
		if sub != root {
			sub.Close()
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		sub = next
	}
	defer sub.Close()
	entries, err := fs.ReadDir(sub.FS(), ".")
	if err != nil {
		return errClone
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".lock") {
			continue
		}
		info, err := sub.Lstat(entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errClone
		}
		if err := sub.Remove(entry.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errClone
		}
	}
	return nil
}

func clearPruneRefs(ctx context.Context, run func(context.Context, []byte, ...string) ([]byte, error)) error {
	out, err := run(ctx, nil, "for-each-ref", "--format=delete %(refname)", pruneRefs)
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return err
	}
	_, err = run(ctx, out, "update-ref", "--stdin")
	return err
}

func existingObjects(ctx context.Context, run func(context.Context, []byte, ...string) ([]byte, error), roots []string) ([]string, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	out, err := run(ctx, []byte(strings.Join(roots, "\n")+"\n"), "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	body, ok := strings.CutSuffix(string(out), "\n")
	if lines := strings.Split(body, "\n"); !ok || len(lines) != len(roots) {
		return nil, errClone
	} else {
		var keep []string
		for i, line := range lines {
			if f := strings.Fields(line); len(f) < 2 || f[0] != roots[i] || !contract.IsCommit(f[0]) || (f[1] == "missing" && len(f) != 2) || (f[1] != "missing" && len(f) != 3) {
				return nil, errClone
			} else if f[1] != "missing" {
				keep = append(keep, f[0])
			}
		}
		return keep, nil
	}
}
