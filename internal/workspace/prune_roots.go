package workspace

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

const (
	maxPruneRefSize = 4096
	maxPruneLogSize = 16 << 20
	maxPruneDepth   = 64
	maxPruneFiles   = 10_000
	zeroOID         = "0000000000000000000000000000000000000000"
)

// collectPruneRoots gathers every object ID referenced by workspace records
// (across all principals) and linked worktree admin directories (including
// .removing) for alias. If any worktree has an unfinished Git operation
// reported by gitcmd.InProgress, inProgress is true while remaining worktree
// directories are still validated. Any unreadable or malformed state fails closed.
func collectPruneRoots(stateDir, alias, cloneDir string) (roots []string, inProgress bool, err error) {
	if !contract.IsAlias(alias) {
		return nil, false, errClone
	}
	var oids []string
	add := func(oid string) error {
		if oid == "" || oid == zeroOID {
			return nil
		}
		if !contract.IsCommit(oid) {
			return errClone
		}
		oids = append(oids, oid)
		return nil
	}
	if err := collectRecordRoots(stateDir, alias, add); err != nil {
		return nil, false, err
	}
	cinfo, err := os.Lstat(cloneDir)
	if errors.Is(err, fs.ErrNotExist) {
		slices.Sort(oids)
		return slices.Compact(oids), false, nil
	}
	if err != nil || cinfo.Mode()&fs.ModeSymlink != 0 || !cinfo.IsDir() {
		return nil, false, errClone
	}
	cloneRoot, err := os.OpenRoot(cloneDir)
	if err != nil {
		return nil, false, errClone
	}
	defer cloneRoot.Close()
	if stat, err := cloneRoot.Stat("."); err != nil || !os.SameFile(cinfo, stat) {
		return nil, false, errClone
	}
	wtRoot, err := openSubdir(cloneRoot, "worktrees")
	if errors.Is(err, fs.ErrNotExist) {
		slices.Sort(oids)
		return slices.Compact(oids), false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer wtRoot.Close()
	entries, err := fs.ReadDir(wtRoot.FS(), ".")
	if err != nil {
		return nil, false, errClone
	}
	wtDir := filepath.Join(cloneDir, "worktrees")
	visited := 0
	for _, entry := range entries {
		admin, err := openSubdir(wtRoot, entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		busy, err := gitcmd.InProgress(filepath.Join(wtDir, entry.Name()))
		if err != nil {
			admin.Close()
			return nil, false, errClone
		}
		if busy {
			inProgress = true
		} else {
			err = collectWorktreeRoots(admin, &visited, add)
		}
		admin.Close()
		if err != nil {
			return nil, false, err
		}
	}
	if inProgress {
		return nil, true, nil
	}
	slices.Sort(oids)
	return slices.Compact(oids), false, nil
}

func collectRecordRoots(stateDir, alias string, add func(string) error) error {
	records, err := store.OpenExisting(stateDir, recordKind)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer records.Close()
	names, err := records.Names()
	if err != nil {
		return err
	}
	addAll := func(ids ...string) error {
		for _, id := range ids {
			if err := add(id); err != nil {
				return err
			}
		}
		return nil
	}
	for _, handle := range names {
		entry, err := load(records, handle)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if entry.Repository != alias {
			continue
		}
		if err := addAll(append([]string{entry.Base}, entry.commits()...)...); err != nil {
			return err
		}
		for p := entry.Publication; p != nil; p = p.Previous {
			if err := add(p.Parent); err != nil {
				return err
			}
		}
		for m := entry.Merge; m != nil; m = m.Next {
			if err := addAll(m.Head, m.Commit, m.Base, m.Tree, m.Saved, m.Carried); err != nil {
				return err
			}
		}
	}
	return nil
}

func collectWorktreeRoots(admin *os.Root, visited *int, add func(string) error) error {
	for _, name := range []string{"HEAD", "ORIG_HEAD", "BISECT_HEAD", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		if err := readPruneRefFile(admin, name, add); err != nil {
			return err
		}
	}
	if err := walkPruneDir(admin, "refs", visited, func(rel string) error {
		return readPruneRefFile(admin, rel, add)
	}); err != nil {
		return err
	}
	return walkPruneDir(admin, "logs", visited, func(rel string) error {
		return readPruneLogFile(admin, rel, add)
	})
}

func openSubdir(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, errClone
	}
	sub, err := parent.OpenRoot(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, errClone
	}
	if stat, err := sub.Stat("."); err != nil || !os.SameFile(info, stat) {
		sub.Close()
		return nil, errClone
	}
	return sub, nil
}

func walkPruneDir(root *os.Root, base string, visited *int, visit func(rel string) error) error {
	type frame struct {
		rel   string
		depth int
	}
	for stack := []frame{{rel: base}}; len(stack) > 0; {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur.depth > maxPruneDepth {
			return errClone
		}
		sub, err := openSubdir(root, cur.rel)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		entries, err := fs.ReadDir(sub.FS(), ".")
		sub.Close()
		if err != nil {
			return errClone
		}
		for _, entry := range entries {
			rel := path.Join(cur.rel, entry.Name())
			einfo, err := root.Lstat(rel)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil || einfo.Mode()&fs.ModeSymlink != 0 {
				return errClone
			}
			if einfo.IsDir() {
				stack = append(stack, frame{rel: rel, depth: cur.depth + 1})
				continue
			}
			if !einfo.Mode().IsRegular() {
				return errClone
			}
			if strings.HasSuffix(entry.Name(), ".lock") {
				continue
			}
			if *visited++; *visited > maxPruneFiles {
				return errClone
			}
			if err := visit(rel); err != nil {
				return err
			}
		}
	}
	return nil
}

func openRegularBounded(root *os.Root, name string, maxSize int64) (*os.File, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
		return nil, errClone
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, errClone
	}
	now, err := f.Stat()
	if err != nil || !now.Mode().IsRegular() || !os.SameFile(info, now) {
		f.Close()
		return nil, errClone
	}
	return f, nil
}

func readPruneRefFile(root *os.Root, name string, add func(string) error) error {
	f, err := openRegularBounded(root, name, maxPruneRefSize)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxPruneRefSize+1))
	if err != nil || len(raw) > maxPruneRefSize {
		return errClone
	}
	for line := range strings.Lines(string(raw)) {
		switch trimmed := strings.TrimSpace(line); {
		case trimmed == "", strings.HasPrefix(trimmed, "ref: "):
		case contract.IsCommit(trimmed):
			if err := add(trimmed); err != nil {
				return err
			}
		default:
			return errClone
		}
	}
	return nil
}

func readPruneLogFile(root *os.Root, name string, add func(string) error) error {
	f, err := openRegularBounded(root, name, maxPruneLogSize)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	var total int64
	scanner := bufio.NewScanner(io.LimitReader(f, maxPruneLogSize+1))
	scanner.Buffer(make([]byte, 4096), 64<<10)
	for scanner.Scan() {
		total += int64(len(scanner.Bytes())) + 1
		if total > maxPruneLogSize+1 {
			return errClone
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !contract.IsCommit(fields[0]) || !contract.IsCommit(fields[1]) {
			return errClone
		}
		if err := add(fields[0]); err != nil {
			return err
		}
		if err := add(fields[1]); err != nil {
			return err
		}
	}
	if scanner.Err() != nil {
		return errClone
	}
	return nil
}
