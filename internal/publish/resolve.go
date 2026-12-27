package publish

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// Resolution is a held merge whose files a person has resolved.
type Resolution struct {
	Head, Base string   // The parents of the merge commit.
	Tree       string   // What the hold has written, with markers in text conflicts.
	Paths      []string // The files of the merge, sorted.
	Same       []string // Those that are on disk as in Tree, sorted.
	Conflicts  []string
	Keep       []string // Conflicts that are right as they are.
}

// Conclude makes the merge commit from the files of the merge as they are on
// disk, and from Head for all others. A file without a conflict that nobody has
// changed is not read, so no limit of a publication applies to it. It moves
// nothing: it writes only objects.
// problems say what is not resolved, and then there is no commit.
func Conclude(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, r Resolution,
	author, committer Identity) (commit string, problems []string, err error) {
	temp, err := os.MkdirTemp("", "pr-guard-index-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(temp)
	w := writer{git, repo, temp, Env(author, committer)}
	trees := map[string]map[string]string{}
	for _, id := range []string{r.Tree, r.Base, r.Head} {
		index := filepath.Join(temp, id)
		if _, err := w.run(ctx, index, nil, "read-tree", id); err != nil {
			return "", nil, err
		}
		if trees[id], err = w.entries(ctx, index); err != nil {
			return "", nil, err
		}
	}
	root, err := os.OpenRoot(repo.WorkTree)
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	problem := func(format, name string) { problems = append(problems, fmt.Sprintf(format, name)) }
	for _, name := range r.Keep {
		if !slices.Contains(r.Conflicts, name) {
			problem("keep names a file that is not in conflict: %.200q", name)
		}
	}

	// Each file with a marker line can read the files of both parents.
	seen := map[string]markers{}

	// The removals come first, so that none takes a new file with it.
	var removed, added strings.Builder
	want := map[string]string{}
	for _, name := range r.Paths {
		tree := trees[r.Tree][name]
		conflict := slices.Contains(r.Conflicts, name)
		var mode, id string
		var content []byte
		if _, same := slices.BinarySearch(r.Same, name); same && !conflict {
			if info := strings.Fields(tree); len(info) == 4 {
				mode, id = info[1], info[2]
			}
		} else if mode, content, err = w.resolved(root, name, tree); err != nil {
			return "", nil, err
		}
		switch {
		case mode == "":
			fmt.Fprintf(&removed, "0 %s\t%s\x00", zeroID, name)
		case ofMerge(name, r.Head, r.Base):
			problem("Git made the name of %.200q: delete this file, after you have saved what you need of it", name)
			continue
		case id != "": // It is as the hold has written it.
		case mode == "160000": // The client cannot edit a submodule.
			id = strings.Fields(tree)[2]
		default:
			out, err := w.run(ctx, "", content, "hash-object", "-w", "--no-filters", "--stdin")
			if err != nil {
				return "", nil, err
			}
			id = strings.TrimSpace(out)
		}
		if mode == "100644" || mode == "100755" {
			entry := ""
			if conflict {
				entry = "H " + mode + " " + id + " 1\n" // One more marker line is left.
			}
			left, err := w.leftMarkers(ctx, content, name, r.Paths, entry, seen, trees[r.Tree],
				trees[r.Head], trees[r.Base])
			if err != nil {
				return "", nil, err
			}
			if left {
				problem("conflict markers are left in %.200q; indent an example of a conflict", name)
				continue
			}
		}
		if mode != "" {
			want[name] = "H " + mode + " " + id + " 0\n"
			fmt.Fprintf(&added, "%s %s\t%s\x00", mode, id, name)
		}
		if conflict && want[name] == tree && !slices.Contains(r.Keep, name) {
			problem("%.200q is in conflict and unchanged: edit it, delete it or name it in keep", name)
		}
	}
	if len(problems) > 0 {
		return "", problems, nil
	}

	index := filepath.Join(temp, r.Head)
	if _, err := w.run(ctx, index, []byte(removed.String()+added.String()), "update-index", "-z", "--index-info"); err != nil {
		return "", nil, err
	}
	built, err := w.entries(ctx, index)
	if err != nil {
		return "", nil, err
	}
	for _, name := range r.Paths {
		if built[name] != want[name] { // Git skips some names and only warns.
			return "", nil, refuse("Git does not accept the path %.200q", name)
		}
	}
	tree, err := w.run(ctx, index, nil, "write-tree")
	if err != nil {
		return "", nil, err
	}
	commit, err = w.run(ctx, index, []byte("Merge the target branch\n"), "commit-tree", strings.TrimSpace(tree),
		"-p", r.Head, "-p", r.Base)
	return strings.TrimSpace(commit), nil, err
}

// resolved is read for a file of a merge. The mode is empty if there is no file.
// tree is the entry that the hold has written.
func (w writer) resolved(root *os.Root, name, tree string) (string, []byte, error) {
	// Below a file or a symbolic link, there is no file, as Git sees it.
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if info, err := root.Lstat(dir); err == nil && !info.IsDir() {
			return "", nil, nil
		}
	}
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil, nil
	case err != nil:
		return "", nil, err
	case info.IsDir():
		if strings.HasPrefix(tree, "H 160000 ") {
			return "160000", nil, nil
		}
		return "", nil, nil // Its files are looked at on their own.
	}
	return read(root, name)
}

// ofMerge reports a name that Git has made for one side of a merge.
func ofMerge(name string, sides ...string) bool {
	at := strings.LastIndexByte(name, '~')
	return at > 0 && slices.ContainsFunc(sides, func(id string) bool { return strings.HasPrefix(name[at+1:], id) })
}
