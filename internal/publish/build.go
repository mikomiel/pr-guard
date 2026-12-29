// Package publish builds the commit of a publication from exactly the named
// files.
//
// The commit is made with "git commit-tree", so no commit hook runs and nothing
// is signed. Author and committer are the given values, never Git settings of the
// workspace. No filter and no line ending rule changes the content.
package publish

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// ErrStale says that the workspace is not what the snapshot saw.
var ErrStale = workspace.ErrStale

const (
	maxFile = workspace.MaxFile
	zeroID  = "0000000000000000000000000000000000000000"
)

var step = func(string) {} // Tests act between two steps.

// Identity is the author or the committer.
type Identity struct{ Name, Email string }

func refuse(format string, args ...any) error {
	return workspace.Refusal(fmt.Sprintf(format, args...))
}

// Env gives Git the author and the committer of a new commit.
func Env(author, committer Identity) []string {
	return []string{"GIT_AUTHOR_NAME=" + author.Name, "GIT_AUTHOR_EMAIL=" + author.Email,
		"GIT_COMMITTER_NAME=" + committer.Name, "GIT_COMMITTER_EMAIL=" + committer.Email}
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

// CommitText is Commit with writeMessage called after blobs and the candidate
// tree exist in the clone, before commit-tree, built, or moving HEAD.
func CommitText(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, req contract.PublishRequest, author, committer Identity,
	keep *os.File, writeMessage func(parent, tree string) (string, error),
	built func(parent, commit string, before map[string]string) error) (string, error) {
	temp, err := os.MkdirTemp("", "pr-guard-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	w := writer{git, repo, temp, Env(author, committer)}
	d, err := w.buildText(ctx, req, writeMessage)
	if err != nil {
		return "", err
	}
	before := map[string]string{}
	for _, name := range req.Paths {
		if entry := d.before[name]; entry != "" {
			before[name] = entry
		}
	}
	step("built")
	if err := built(d.head, d.commit, before); err != nil {
		return "", err
	}
	commit, err := w.record(ctx, d, keep)
	switch {
	case commit == "":
		if stored := built("", "", nil); stored != nil {
			err = errors.Join(err, stored)
		}
	case err == nil:
		step("indexed")
		err = built(d.head, commit, nil)
	}
	return commit, err
}

// build makes the commit of the named files. It writes only objects and files
// in w.temp.
func (w writer) build(ctx context.Context, req contract.PublishRequest) (draft, error) {
	return w.buildText(ctx, req, nil)
}

func (w writer) buildText(ctx context.Context, req contract.PublishRequest,
	writeMessage func(parent, tree string) (string, error)) (draft, error) {
	if len(req.Paths) == 0 || writeMessage == nil && req.Title == "" {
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
	if len(state.Nested) > 0 {
		return draft{}, refuse("the workspace has a nested repository, move or remove it first: %.200q", state.Nested[0])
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
		mode, content, err := workspace.ReadFile(root, name)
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
		if mode != "120000" {
			left, err := w.leftMarkers(ctx, content, name, named, before[name], nil, nil, head)
			if err != nil {
				return draft{}, err
			}
			if left {
				return draft{}, refuse("conflict markers are left in %.200q; indent an example of a conflict", name)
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
	tree = strings.TrimSpace(tree)
	message := req.Title + "\n"
	if req.Body != "" {
		message += "\n" + strings.TrimRight(req.Body, "\n") + "\n"
	}
	if writeMessage != nil {
		written, err := writeMessage(state.Head, tree)
		if err != nil {
			return draft{}, err
		}
		if written == "" {
			return draft{}, refuse("a new commit needs paths and a title")
		}
		message = strings.TrimRight(written, "\n") + "\n"
	}
	commit, err := w.run(ctx, treeIndex, []byte(message), "commit-tree", tree, "-p", state.Head)
	if err != nil {
		return draft{}, err
	}
	return draft{state.Head, strings.TrimSpace(commit), strings.TrimSpace(branch), before, info}, nil
}

// leftMarkers reports if a file has a conflict that no parent of the commit has
// at a named path. Such a conflict is documentation, also in a copy or in a file
// that moved. In a file that the index has in conflict, one more loose marker
// line than the file had is enough. entry is what the index has of the file.
// held is what the hold of a merge has written, or nil: a resolution of it can
// keep the lines of seven "=" of both sides.
func (w writer) leftMarkers(ctx context.Context, content []byte, name string, named []string, entry string,
	seen map[string]markers, held map[string]string, parents ...map[string]string) (bool, error) {
	found := findMarkers(content)
	info := strings.Fields(entry) // flag mode id stage
	if len(info) < 4 || info[3] == "0" {
		found.loose = nil
	}
	if len(found.conflicts) == 0 && len(found.loose) == 0 {
		return false, nil
	}
	added := !slices.ContainsFunc(parents, func(files map[string]string) bool { return files[name] != "" })
	read := func(files map[string]string, path string) (markers, error) {
		info := strings.Fields(files[path])
		if len(info) != 4 || info[1] == "160000" {
			return markers{}, nil
		}
		if had, ok := seen[info[2]]; ok {
			return had, nil
		}
		blob, err := w.git.Run(ctx, gitcmd.Command{Repo: w.repo, Args: []string{"cat-file", "blob", info[2]}, MaxOutput: maxFile})
		if err != nil {
			return markers{}, err
		}
		had := findMarkers(blob)
		if seen != nil {
			seen[info[2]] = had
		}
		return had, nil
	}
	loose := map[string]int{}
	for _, path := range named {
		own := path == name || added // A new name can be a file that moved.
		if !own && len(found.conflicts) == 0 {
			continue // Only a documented conflict can come from another file.
		}
		for _, files := range parents {
			had, err := read(files, path)
			if err != nil {
				return false, err
			}
			maps.DeleteFunc(found.conflicts, func(text string, _ bool) bool { return had.conflicts[text] })
			if own {
				for line, n := range had.loose {
					loose[line] = max(loose[line], n)
				}
			}
		}
	}
	if held != nil {
		had, err := read(held, name)
		if err != nil {
			return false, err
		}
		loose["======="] = max(loose["======="], had.spare)
	}
	for line, n := range found.loose {
		if n > loose[line] {
			return true, nil
		}
	}
	return len(found.conflicts) > 0, nil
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
