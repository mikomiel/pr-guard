// Package publish builds the commit of a publication from exactly the named
// files.
//
// The commit is made with "git commit-tree", so no commit hook runs and nothing
// is signed. Author and committer are the given values, never Git settings of the
// workspace. No filter and no line ending rule changes the content.
package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// ErrStale says that the workspace is not what the snapshot saw.
var ErrStale = errors.New("the workspace changed after the snapshot")

const (
	maxFile = 100 << 20 // Bytes. Each file is read into memory.
	zeroID  = "0000000000000000000000000000000000000000"
)

var step = func(string) {} // Tests act between two steps.

// Identity is the author or the committer.
type Identity struct{ Name, Email string }

func refuse(format string, args ...any) error {
	return workspace.Refusal(fmt.Sprintf(format, args...))
}

// writer runs Git for one publication. temp is a directory outside the
// workspace for its index files.
type writer struct {
	git  *gitcmd.Runner
	repo gitcmd.Repo
	temp string
	env  []string // The author and the committer.
}

func (w writer) run(ctx context.Context, index string, stdin []byte, args ...string) (string, error) {
	out, err := w.git.Run(ctx, gitcmd.Command{Repo: w.repo, Index: index, Stdin: stdin, Args: args, Env: w.env})
	return string(out), err
}

// entries maps each path of an index to its flag, mode, ID and stage. An empty
// index is the one of the workspace.
func (w writer) entries(ctx context.Context, index string) (map[string]string, error) {
	out, err := w.run(ctx, index, nil, "ls-files", "-v", "--stage", "-z")
	m := map[string]string{}
	for record := range strings.SplitSeq(out, "\x00") {
		if info, name, ok := strings.Cut(record, "\t"); ok {
			m[name] += info + "\n" // A conflict has several.
		}
	}
	return m, err
}

// draft is a commit that no ref names yet.
type draft struct {
	head, commit string
	branch       string            // The ref that HEAD names, or "HEAD".
	before       map[string]string // The index before the snapshot was compared.
	info         []byte            // Lines for "update-index --index-info".
}

// build makes the commit of the named files. It writes only objects and files
// in w.temp.
func (w writer) build(ctx context.Context, req contract.PublishRequest) (draft, error) {
	if len(req.Paths) == 0 || req.Title == "" {
		return draft{}, refuse("a new commit needs paths and a title")
	}
	treeIndex := filepath.Join(w.temp, "tree")
	// Read the index first. A later change of it shows under the lock.
	before, err := w.entries(ctx, "")
	if err != nil {
		return draft{}, err
	}
	branch, err := w.run(ctx, "", nil, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return draft{}, err
	}
	state, err := workspace.Take(ctx, w.git, w.repo, req.ExpectedTip)
	if err != nil {
		return draft{}, err
	}
	if state.Snapshot != req.Snapshot {
		return draft{}, ErrStale
	}
	named := slices.Sorted(slices.Values(req.Paths))
	if err := sameNames(named, slices.Sorted(maps.Keys(state.Files)), "it is not a change", "a change is not named"); err != nil {
		return draft{}, err
	}
	out, err := w.run(ctx, "", nil, "status", "--porcelain", "-z", "--no-renames", "--untracked-files=all")
	if err != nil {
		return draft{}, err
	}
	var visible []string
	onDisk := map[string]bool{} // Status shows that the file differs from the index.
	for record := range strings.SplitSeq(out, "\x00") {
		if len(record) > 3 {
			visible = append(visible, record[3:])
			onDisk[record[3:]] = onDisk[record[3:]] || record[1] != ' '
		}
	}
	slices.Sort(visible)
	if err := sameNames(slices.Compact(visible), named, "a change is not named", "git status hides its change"); err != nil {
		return draft{}, err
	}
	// A staged change shows a path, also if status hides a later edit of it.
	for _, c := range state.Changes {
		if c.Status[1] != ' ' && !onDisk[c.Path] {
			return draft{}, refuse("git status hides its change: %.200q", c.Path)
		}
	}

	root, err := os.OpenRoot(w.repo.WorkTree)
	if err != nil {
		return draft{}, err
	}
	defer root.Close()
	if _, err := w.run(ctx, treeIndex, nil, "read-tree", state.Head); err != nil {
		return draft{}, err
	}
	head, err := w.entries(ctx, treeIndex)
	if err != nil {
		return draft{}, err
	}
	headID := func(name string) string {
		if info := strings.Fields(head[name]); len(info) == 4 { // flag mode id stage
			return info[2]
		}
		return ""
	}
	old := map[string]bool{} // Contents that the commit has at named paths.
	for _, name := range named {
		old[headID(name)] = true
	}
	step("hash")
	var lines strings.Builder
	want := map[string]string{}
	for _, name := range named {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if info, err := root.Lstat(dir); err == nil && info.Mode()&fs.ModeSymlink != 0 {
				return draft{}, refuse("the path leads through a symbolic link: %.200q", name)
			}
		}
		seen := state.Files[name]
		if seen.Mode == "" {
			fmt.Fprintf(&lines, "0 %s\t%s\x00", zeroID, name)
			continue
		}
		mode, content, err := read(root, name)
		if err != nil {
			return draft{}, err
		}
		// This is what makes the commit match the snapshot.
		if mode != seen.Mode || sha256.Sum256(content) != seen.Sum {
			return draft{}, ErrStale
		}
		id, err := w.run(ctx, treeIndex, content, "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return draft{}, err
		}
		id = strings.TrimSpace(id)
		// Markers that the commit already has are documentation, also in a file
		// that only moved.
		entry := strings.Fields(before[name])
		unmerged := len(entry) > 3 && entry[3] != "0"
		if n := conflicts(content, unmerged); mode != "120000" && n != [4]int{} && !old[id] {
			var had [4]int
			if headID(name) != "" {
				blob, err := w.run(ctx, treeIndex, nil, "cat-file", "blob", headID(name))
				if err != nil {
					return draft{}, err
				}
				had = conflicts([]byte(blob), unmerged)
			}
			for kind := range n {
				if n[kind] > had[kind] {
					return draft{}, refuse("conflict markers are left in %.200q; indent an example of a conflict", name)
				}
			}
		}
		fmt.Fprintf(&lines, "%s %s\t%s\x00", mode, id, name)
		want[name] = "H " + mode + " " + id + " 0\n"
	}
	// An entry replaces a file or a directory that is in its way.
	info := []byte(lines.String())
	if _, err := w.run(ctx, treeIndex, info, "update-index", "-z", "--index-info"); err != nil {
		return draft{}, err
	}
	built, err := w.entries(ctx, treeIndex)
	if err != nil {
		return draft{}, err
	}
	for _, name := range named {
		if built[name] != want[name] { // Git skips some names and only warns.
			return draft{}, refuse("Git does not accept the path %.200q", name)
		}
	}
	tree, err := w.run(ctx, treeIndex, nil, "write-tree")
	if err != nil {
		return draft{}, err
	}
	current, err := w.run(ctx, treeIndex, nil, "rev-parse", state.Head+"^{tree}")
	if err != nil {
		return draft{}, err
	}
	if tree == current {
		return draft{}, refuse("the named files have no change to commit")
	}
	message := req.Title + "\n"
	if req.Body != "" {
		message += "\n" + strings.TrimRight(req.Body, "\n") + "\n"
	}
	commit, err := w.run(ctx, treeIndex, []byte(message), "commit-tree", strings.TrimSpace(tree), "-p", state.Head)
	if err != nil {
		return draft{}, err
	}
	return draft{state.Head, strings.TrimSpace(commit), strings.TrimSpace(branch), before, info}, nil
}

// sameNames compares two sorted lists. It names the first path that only one has.
func sameNames(a, b []string, onlyA, onlyB string) error {
	for _, name := range a {
		if _, ok := slices.BinarySearch(b, name); !ok {
			return refuse("%s: %.200q", onlyA, name)
		}
	}
	for _, name := range b {
		if _, ok := slices.BinarySearch(a, name); !ok {
			return refuse("%s: %.200q", onlyB, name)
		}
	}
	return nil
}

// read returns the Git mode and the content of a file, or the target of a link.
func read(root *os.Root, name string) (string, []byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", nil, ErrStale
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := root.Readlink(name)
		if err != nil {
			return "", nil, ErrStale
		}
		return "120000", []byte(target), nil
	}
	// Without O_NONBLOCK, a pipe that replaced the file would block.
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", nil, ErrStale
	}
	defer file.Close()
	if now, err := file.Stat(); err != nil || !now.Mode().IsRegular() {
		return "", nil, ErrStale
	}
	content, err := io.ReadAll(io.LimitReader(file, maxFile+1))
	if err != nil {
		return "", nil, ErrStale
	}
	if len(content) > maxFile {
		return "", nil, refuse("the file is too large: %.200q", name)
	}
	if info.Mode()&0o100 != 0 {
		return "100755", content, nil
	}
	return "100644", content, nil
}

// conflicts counts complete conflicts in a text, in n[0]: a line that starts with
// seven "<", later a line of seven "=", later a line that starts with seven ">".
// After seven "<", "|" or ">" comes a space or the end of the line. Indented
// lines do not count, and neither does a binary file. In a file that Git lists as
// in conflict, each marker line counts by itself, one number for each kind.
func conflicts(content []byte, unmerged bool) (n [4]int) {
	if bytes.IndexByte(content, 0) >= 0 {
		return n
	}
	marker := func(line, mark string) bool {
		rest, ok := strings.CutPrefix(line, strings.Repeat(mark, 7))
		return ok && (rest == "" || rest[0] == ' ')
	}
	found := 0 // Marker lines of the current conflict.
	for line := range strings.Lines(string(content)) {
		line = strings.TrimRight(line, "\r\n")
		var kind int
		switch {
		case marker(line, "<"):
			kind = 0
		case line == "=======":
			kind = 1
		case marker(line, ">"):
			kind = 2
		case marker(line, "|"):
			kind = 3
		default:
			continue
		}
		switch {
		case unmerged:
			n[kind]++
		case kind == 0:
			found = 1
		case found == 1 && kind == 1:
			found = 2
		case found == 2 && kind == 2:
			n[0], found = n[0]+1, 0
		}
	}
	return n
}
