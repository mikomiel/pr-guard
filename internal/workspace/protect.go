package workspace

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// Move takes a workspace from one tree to another. A merge, a fast-forward and
// a checkout go from the current commit to the result. An abort goes back from
// the tree of the merge to the earlier commit.
type Move struct {
	Repo     gitcmd.Repo // With a work tree.
	From, To string      // Full IDs of a tree or a commit.
	// Tracked files whose local edits the move drops, for an abort. It never
	// covers a file that is not in the index, or another repository.
	Discard []string
	Keep    *os.File // Git holds it open while it writes.
}

// Obstacle is something on disk that a Move would overwrite, remove or follow.
type Obstacle struct {
	Path    string // Relative to the workspace.
	Tracked bool   // A local edit of a tracked file. Otherwise ignored or untracked.
}

// InTheWayError says why a Move did not start. The workspace has not changed.
type InTheWayError struct{ Files []Obstacle } // Sorted by path.

func (e *InTheWayError) Error() string {
	return fmt.Sprintf("local files are in the way, the first is %.200q", e.Files[0].Path)
}

// The output limit for a listing of all files. The runner itself allows as much
// for the same listing of the index.
const maxListing = 64 << 20

// Apply moves the index and the files of a workspace from m.From to m.To. It
// does not move HEAD. It is the only way to do this: "git read-tree -u" deletes
// and overwrites ignored files without a message, so Apply first looks at every
// path that the move touches.
//
// Git does not lock the files. A program that creates or edits a file between
// the check and the write of Git can still lose it. Git itself then refuses an
// edit of a tracked file and, without Discard, a new file that is not ignored.
//
// Only after an InTheWayError is it sure that nothing has changed. If Git stops
// part way, for example on a cancel, new files can be on disk but not in the
// index. A repeat then refuses them as untracked, also with Discard. The caller
// must report this, and someone has to move those files away first. The index
// can also have a part of the move, and then a person has to repair it.
func Apply(ctx context.Context, git *gitcmd.Runner, m Move) error {
	run := func(args ...string) (string, error) {
		out, err := git.Run(ctx, gitcmd.Command{Repo: m.Repo, Args: args, MaxOutput: maxListing, Keep: m.Keep})
		return string(out), err
	}
	removed, err := check(ctx, run, m)
	if err != nil {
		return err
	}
	// Git refuses to write a file whose removal is staged, also with --reset.
	if removed != "" {
		if _, err := git.Run(ctx, gitcmd.Command{Repo: m.Repo, Stdin: []byte(removed), Keep: m.Keep,
			Args: []string{"update-index", "-z", "--index-info"}}); err != nil {
			return err
		}
	}
	// Git takes a file with a new time for an edit until the index knows it.
	if _, err := run("update-index", "-q", "--unmerged", "--refresh"); err != nil {
		return err
	}
	how := "-m"
	if len(m.Discard) > 0 {
		how = "--reset" // It also drops the stages of a conflict.
	}
	_, err = run("read-tree", how, "-u", m.From, m.To)
	return err
}

// entry is a file of a tree or of the index. The zero value means none.
type entry struct{ mode, id string }

const submodule = "160000"

type guard struct {
	root            *os.Root
	from, to, index map[string]entry
	discard         []string
	dirs            map[string][]string // The names in each directory that was read.
	found           map[string]bool     // Path to Obstacle.Tracked.
}

// check also returns the entries of From, as input for update-index, whose
// staged removal the move drops.
func check(ctx context.Context, run func(...string) (string, error), m Move) (string, error) {
	g := &guard{discard: m.Discard, dirs: map[string][]string{}, found: map[string]bool{}}
	var err error
	for _, tree := range []struct {
		id    string
		files *map[string]entry
	}{{m.From, &g.from}, {m.To, &g.to}} {
		// A name could move to another tree between the check and the move.
		if len(tree.id) != 40 || strings.Trim(tree.id, "0123456789abcdef") != "" {
			return "", errors.New("a move needs full object IDs")
		}
		// mode type id
		if *tree.files, _, err = listing(run, 2, "ls-tree", "-r", "-z", "--full-tree", tree.id); err != nil {
			return "", err
		}
	}
	index, conflicts, err := listing(run, 1, "ls-files", "--stage", "-z") // mode id stage
	if err != nil {
		return "", err
	}
	g.index = index
	if g.root, err = os.OpenRoot(m.Repo.WorkTree); err != nil {
		return "", err
	}
	defer g.root.Close()

	paths := maps.Clone(g.from)
	maps.Copy(paths, g.to)
	// A conflict is looked at also when the trees agree: Git restores its file.
	for name := range conflicts {
		g.add(name)
		paths[name] = g.from[name]
	}
	// The files that Git writes, and their directories.
	written, above := map[string]bool{}, map[string]bool{}
	var removed strings.Builder
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		if g.from[name] == g.to[name] && !conflicts[name] {
			continue
		}
		if g.to[name] != (entry{}) {
			written[name] = true
			for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
				above[dir] = true
			}
		}
		if g.index[name] != g.from[name] {
			g.add(name) // A staged change.
			if g.index[name] == (entry{}) && g.to[name] != (entry{}) {
				fmt.Fprintf(&removed, "%s %s 0\t%s\x00", g.from[name].mode, g.from[name].id, name)
			}
		}
		if err := g.look(name); err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	// Staged files that From does not have, where the move needs a directory or a
	// file in their place. The disk may no longer have them.
	for name := range g.index {
		if g.from[name] != (entry{}) {
			continue
		}
		if above[name] {
			g.add(name)
		}
		// Git keeps a staged file below one that it should write and leaves that one
		// out, also with --reset. So Discard does not help. A conflict it does drop.
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if written[dir] && !conflicts[name] {
				g.found[name] = true
			}
		}
	}
	if len(g.found) == 0 {
		return removed.String(), nil
	}
	blocked := &InTheWayError{}
	for _, name := range slices.Sorted(maps.Keys(g.found)) {
		blocked.Files = append(blocked.Files, Obstacle{name, g.found[name]})
	}
	return "", blocked
}

// listing maps each path of "ls-tree" or "ls-files --stage" to its mode and to
// the ID in the given field. The second result has the paths in conflict.
func listing(run func(...string) (string, error), id int, args ...string) (map[string]entry, map[string]bool, error) {
	out, err := run(args...)
	files, conflicts := map[string]entry{}, map[string]bool{}
	for record := range strings.SplitSeq(out, "\x00") {
		info, name, ok := strings.Cut(record, "\t")
		if fields := strings.Fields(info); ok && len(fields) == 3 {
			files[name] = entry{fields[0], fields[id]}
			if args[0] == "ls-files" && fields[2] != "0" {
				conflicts[name] = true
			}
		}
	}
	return files, conflicts, err
}

func (g *guard) add(name string) {
	tracked := g.index[name] != entry{}
	if !tracked && g.from[name] != (entry{}) {
		// A staged removal. A file that is still there is not tracked any more. What
		// is in a directory is looked at on its own.
		info, err := g.root.Lstat(name)
		tracked = err != nil || info.IsDir()
	}
	if !tracked || !slices.Contains(g.discard, name) {
		g.found[name] = tracked
	}
}

// look walks down to one path that the move changes. It never goes through a
// link or into another repository.
func (g *guard) look(name string) error {
	before, after := g.from[name], g.to[name]
	parts := strings.Split(name, "/")
	at := "." // The path so far, with the names as the disk has them.
	for i, part := range parts {
		info, err := g.root.Lstat(path.Join(at, part))
		if errors.Is(err, fs.ErrNotExist) {
			if before != (entry{}) && after != (entry{}) {
				g.add(name) // The move would undo a local removal.
			}
			return nil
		}
		if err != nil {
			return err
		}
		if at, err = g.spelled(at, part, info); err != nil {
			return err
		}
		switch {
		case i < len(parts)-1 && info.IsDir():
			if _, err := g.root.Lstat(at + "/.git"); !errors.Is(err, fs.ErrNotExist) {
				g.found[at] = false // Another repository.
				return nil
			}
			continue
		case i < len(parts)-1: // A file or a link where a directory must be.
		case info.IsDir():
			// Git leaves the directory of a submodule as it is.
			if after.mode == submodule || before.mode == submodule && after == (entry{}) {
				return nil
			}
			if before != (entry{}) && before.mode != submodule {
				g.add(name)
			}
			return g.empties(at)
		case before != (entry{}):
			same, err := g.same(at, info, before)
			if !same {
				g.add(name)
			}
			return err
		}
		goes, err := g.goes(at, info)
		if !goes {
			g.add(at)
		}
		return err
	}
	return nil
}

// spelled returns the path of an entry with the name that its directory has. It
// differs on a disk that ignores case or the Unicode form.
func (g *guard) spelled(dir, name string, info fs.FileInfo) (string, error) {
	names, err := g.list(dir)
	if err != nil || slices.Contains(names, name) {
		return path.Join(dir, name), err
	}
	for _, other := range names {
		if found, err := g.root.Lstat(path.Join(dir, other)); err == nil && os.SameFile(found, info) {
			return path.Join(dir, other), nil
		}
	}
	return "", fmt.Errorf("cannot find %.200q in its directory", name)
}

func (g *guard) list(dir string) ([]string, error) {
	if names, ok := g.dirs[dir]; ok {
		return names, nil
	}
	// Without O_NONBLOCK, a pipe that replaced the directory would block.
	d, err := g.root.OpenFile(dir, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	g.dirs[dir], err = d.Readdirnames(-1)
	return g.dirs[dir], err
}

// empties finds what stops a directory from going away. Empty directories do
// not.
func (g *guard) empties(dir string) error {
	names, err := g.list(dir)
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.EqualFold(name, ".git") {
			g.found[dir] = false // Another repository, also where a tracked file was.
			continue
		}
		name = path.Join(dir, name)
		info, err := g.root.Lstat(name)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := g.empties(name); err != nil {
				return err
			}
			continue
		}
		goes, err := g.goes(name, info)
		if err != nil {
			return err
		}
		if !goes {
			g.add(name)
		}
	}
	return nil
}

// goes says whether the move removes this file and From has all of it.
func (g *guard) goes(name string, info fs.FileInfo) (bool, error) {
	if g.from[name] == (entry{}) || g.to[name] != (entry{}) {
		return false, nil
	}
	return g.same(name, info, g.from[name])
}

// same compares a file or a link with its entry. It reads the content and
// believes no flag or cached status of the index.
func (g *guard) same(name string, info fs.FileInfo, want entry) (bool, error) {
	var content io.Reader
	size, mode := info.Size(), "100644"
	switch {
	case info.Mode().Type() == fs.ModeSymlink:
		target, err := g.root.Readlink(name)
		if err != nil {
			return false, err
		}
		content, size, mode = strings.NewReader(target), int64(len(target)), "120000"
	case info.Mode().IsRegular():
		file, err := g.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return false, err
		}
		defer file.Close()
		content = file
		if info.Mode()&0100 != 0 {
			mode = "100755"
		}
	default:
		return false, nil
	}
	if mode != want.mode {
		return false, nil
	}
	id := sha1.New()
	fmt.Fprintf(id, "blob %d\x00", size)
	_, err := io.Copy(id, content)
	return fmt.Sprintf("%x", id.Sum(nil)) == want.id, err
}
