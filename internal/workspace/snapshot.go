// Package workspace looks at workspaces in which an agent can edit every file.
package workspace

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// Refusal is a state that pr-guard cannot report. Its text is for problems.
type Refusal string

func (r Refusal) Error() string { return string(r) }

const (
	errChanged = Refusal("the workspace changed while pr-guard read it, try again")
	maxPath    = 4096     // Bytes. It bounds the depth of a work tree.
	maxSmall   = 64 << 10 // The largest changed .gitattributes that is checked.
	maxPointer = 1024     // A Git LFS pointer is smaller.
	batch      = 8000     // Objects. Their pointers fit in the output limit.
	gitlink    = "160000"
	emptyBlob  = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	lfsPointer = "version https://git-lfs.github.com/spec/"
	lfsFilter  = "filter=lfs"
)

var (
	afterRead  = func(string) {} // Tests change a file here.
	maxEntries = 200_000         // Files and directories of a work tree that are not ignored.
)

// State is what a client sees of a workspace.
type State struct {
	Head     string
	Snapshot string
	Changes  []contract.Change
	// Files has the content on disk of each changed path, both names of a rename.
	Files map[string]File
	// Nested has the path of the ".git" of each nested repository. Each is also
	// a change. Hidden has the files at or below them, which are no changes.
	Nested []string
	Hidden map[string]File
}

// File is the content of a path as the snapshot saw it. Mode is empty if there
// is no file. Sum is the SHA-256 of the content, or of the target of a link.
type File struct {
	Mode string
	Sum  [sha256.Size]byte
}

// Take reports how a workspace differs from its current commit. tip is part of
// the snapshot. It reads every file and believes no flag or cached file status
// of the index. It writes nothing and runs no filter. Ignored files are left
// out, and .gitignore files of the workspace decide what is ignored.
// Git does not look into a nested repository, so there every file counts.
//
// It reads everything twice. Two different results mean that something changed,
// and so does another size or modification time of a file. A program that writes
// the same states in both passes and also restores the times is not detected.
//
// A .gitignore that is a named pipe makes Git wait until the time limit.
func Take(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, tip string) (State, error) {
	first, before, err := observe(ctx, git, repo, tip)
	if err != nil {
		return State{}, err
	}
	second, after, err := observe(ctx, git, repo, tip)
	if err != nil {
		return State{}, err
	}
	if first.Snapshot != second.Snapshot || before != after {
		return State{}, errChanged
	}
	return second, nil
}

// version is one content of a path. The zero value means that there is none.
type version struct{ mode, id string }

// file holds the versions of one path: in the commit, in the index (stage 0, or
// 1 to 3 of a conflict) and on disk.
type file struct {
	head  version
	index [4]version
	work  version
	sum   [sha256.Size]byte // Of work, so that the snapshot does not rest on SHA-1.
	skip  bool              // skip-worktree
	stamp string            // Size and time of work. Not part of the snapshot.
	lfs   bool              // work is an LFS pointer, or attributes that name LFS.
}

// inGit reports whether a path is, or is below, a ".git".
func inGit(name string) bool {
	return slices.ContainsFunc(strings.Split(name, "/"), isGit)
}

// isGit also matches what a disk that ignores case takes for ".git".
func isGit(name string) bool { return strings.EqualFold(name, ".git") }

func (f *file) isLink() bool {
	return f.head.mode == gitlink || slices.ContainsFunc(f.index[:], func(v version) bool { return v.mode == gitlink })
}

type reader struct {
	ctx  context.Context
	git  *gitcmd.Runner
	repo gitcmd.Repo
	root *os.Root
}

func (r *reader) run(stdin []byte, args ...string) ([]byte, error) {
	out, err := r.git.Run(r.ctx, gitcmd.Command{Repo: r.repo, Args: args, Stdin: stdin})
	if errors.Is(err, gitcmd.ErrUnsafe) || errors.Is(err, gitcmd.ErrOutputTooLarge) {
		err = errors.Join(Refusal(err.Error()), err)
	}
	return out, err
}

// records splits each record of the output of a command with -z at the first tab.
func (r *reader) records(add func(info []string, name string), args ...string) error {
	out, err := r.run(nil, args...)
	if err != nil {
		return err
	}
	for record := range strings.SplitSeq(string(out), "\x00") {
		if info, name, ok := strings.Cut(record, "\t"); ok {
			add(strings.Fields(info), name)
		}
	}
	return nil
}

// observe reads the workspace once. The second result changes when a file is
// written, also if the content is the same again.
func observe(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, tip string) (State, string, error) {
	if info, err := os.Lstat(repo.WorkTree); err != nil || !info.IsDir() {
		return State{}, "", Refusal("the workspace is not a directory")
	}
	root, err := os.OpenRoot(repo.WorkTree)
	if err != nil {
		return State{}, "", err
	}
	defer root.Close()
	r := &reader{ctx: ctx, git: git, repo: repo, root: root}
	out, err := r.run(nil, "rev-parse", "--verify", "HEAD^{commit}")
	if _, exit := err.(*gitcmd.ExitError); exit {
		return State{}, "", Refusal("HEAD is not a commit, ask the operator")
	} else if err != nil {
		return State{}, "", err
	}
	head := strings.TrimSpace(string(out))

	files := map[string]*file{}
	at := func(name string) *file {
		if files[name] == nil {
			files[name] = &file{}
		}
		return files[name]
	}
	err = r.records(func(info []string, name string) { // mode type id
		at(name).head = version{info[0], info[2]}
	}, "ls-tree", "-r", "-z", "--full-tree", head)
	if err != nil {
		return State{}, "", err
	}
	err = r.records(func(info []string, name string) { // tag mode id stage
		f := at(name)
		stage, _ := strconv.Atoi(info[3])
		f.index[stage&3], f.skip = version{info[1], info[2]}, info[0] == "S"
	}, "ls-files", "-t", "--stage", "-z")
	if err != nil {
		return State{}, "", err
	}
	out, err = r.run(nil, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return State{}, "", err
	}
	ignored := map[string]bool{}
	for name := range strings.SplitSeq(string(out), "\x00") {
		ignored[strings.TrimSuffix(name, "/")] = true
	}
	disk, nested, err := r.walk(files, ignored)
	if err != nil {
		return State{}, "", err
	}
	for name := range disk {
		at(name)
	}
	stamps := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := files[name]
		kind, found := disk[name]
		switch {
		case f.isLink() && found && kind.IsDir():
			f.work = f.head // walk refuses a submodule with content.
		case found && !kind.IsDir():
			if err := r.read(name, kind, f); err != nil {
				return State{}, "", err
			}
		}
		fmt.Fprintf(stamps, "%q %s\n", name, f.stamp)
		if f.skip && f.work == (version{}) {
			return State{}, "", Refusal(fmt.Sprintf("sparse checkout is not supported: %.200q is left out", name))
		}
	}
	state, err := r.report(head, tip, files, nested)
	return state, string(stamps.Sum(nil)), err
}

// walk lists what is on disk under its exact name, also on a disk that ignores
// case. Git skips a directory that it cannot read without an error, so pr-guard
// lists the directories itself. The second result has each nested ".git".
func (r *reader) walk(files map[string]*file, ignored map[string]bool) (map[string]fs.FileMode, []string, error) {
	disk := map[string]fs.FileMode{}
	nested := []string{}
	seen := 0 // All entries so far.
	for dirs := []string{"."}; len(dirs) > 0; {
		dir := dirs[len(dirs)-1]
		dirs = dirs[:len(dirs)-1]
		unreadable := Refusal(fmt.Sprintf("cannot read the directory %.200q", dir))
		// Without O_NONBLOCK, a pipe that replaced the directory would block.
		d, err := r.root.OpenFile(dir, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, nil, unreadable
		}
		var entries []fs.DirEntry
		for err == nil && seen+len(entries) <= maxEntries && r.ctx.Err() == nil {
			var batch []fs.DirEntry
			batch, err = d.ReadDir(1024)
			entries = append(entries, batch...)
		}
		d.Close()
		// Each open starts at the root, so a deep tree is slow to walk.
		if r.ctx.Err() != nil {
			return nil, nil, r.ctx.Err()
		}
		if seen += len(entries); seen > maxEntries {
			return nil, nil, Refusal("the workspace has too many files")
		}
		if err != io.EOF {
			return nil, nil, unreadable
		}
		if f := files[dir]; f != nil && f.isLink() && len(entries) > 0 {
			return nil, nil, Refusal(fmt.Sprintf("submodules with content are not supported: %.200q", dir))
		}
		for _, entry := range entries {
			name, kind := path.Join(dir, entry.Name()), entry.Type()
			if dir == "." && isGit(entry.Name()) {
				// The .git file of the workspace itself is not content.
				if entry.Name() == ".git" && kind.IsRegular() {
					continue
				}
				return nil, nil, Refusal("the .git file of the workspace was replaced, ask the operator")
			}
			if isGit(entry.Name()) && !inGit(dir) {
				nested = append(nested, name)
			}
			switch {
			case len(name) > maxPath:
				return nil, nil, Refusal(fmt.Sprintf("a path is too long: %.200q", name))
			case ignored[name]:
				continue
			case kind.IsDir():
				dirs = append(dirs, name)
				// A directory counts only as the content of a submodule.
				if f := files[name]; f == nil || !f.isLink() {
					continue
				}
			case files[name] == nil && kind&^fs.ModeSymlink != 0:
				continue // Git never takes an untracked pipe or socket.
			}
			disk[name] = kind
		}
	}
	slices.Sort(nested)
	return disk, nested, nil
}

// read hashes a file or the target of a link with bounded memory.
func (r *reader) read(name string, kind fs.FileMode, f *file) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	unreadable := Refusal(fmt.Sprintf("cannot read %.200q", name))
	info, err := r.root.Lstat(name)
	if err != nil || info.Mode().Type() != kind {
		return errChanged
	}
	var content io.Reader
	size, mode := info.Size(), "100644"
	switch {
	case kind == fs.ModeSymlink:
		target, err := r.root.Readlink(name)
		if err != nil {
			return unreadable
		}
		content, size, mode = strings.NewReader(target), int64(len(target)), "120000"
	case kind.IsRegular():
		opened, err := r.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return unreadable
		}
		defer opened.Close()
		if now, err := opened.Stat(); err != nil || !os.SameFile(info, now) {
			return errChanged
		}
		content = opened
		if info.Mode()&0100 != 0 {
			mode = "100755"
		}
	default:
		return Refusal(fmt.Sprintf("not a file or a link: %.200q", name))
	}
	id, sum, start := sha1.New(), sha256.New(), &bytes.Buffer{}
	fmt.Fprintf(id, "blob %d\x00", size)
	all := io.MultiWriter(id, sum)
	content = stoppable{r.ctx, content}
	n, err := io.CopyN(io.MultiWriter(all, start), content, min(size, maxSmall))
	if err == nil {
		// One byte more than the size shows a file that grew.
		var rest int64
		rest, err = io.Copy(all, io.LimitReader(content, size-n+1))
		n += rest
	}
	afterRead(name)
	if r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	if err != nil && err != io.EOF {
		return unreadable
	}
	if n != size {
		return errChanged
	}
	f.work = version{mode, fmt.Sprintf("%x", id.Sum(nil))}
	f.sum = [sha256.Size]byte(sum.Sum(nil))
	f.stamp = fmt.Sprint(size, info.ModTime().UnixNano())
	f.lfs = bytes.HasPrefix(start.Bytes(), []byte(lfsPointer))
	if strings.EqualFold(path.Base(name), ".gitattributes") {
		// The commit may not have this content, so it is checked here.
		f.lfs = f.lfs || size > maxSmall || bytes.Contains(start.Bytes(), []byte(lfsFilter))
	}
	return nil
}

// stoppable ends the read of a very large file at the time limit.
type stoppable struct {
	ctx context.Context
	in  io.Reader
}

func (s stoppable) Read(b []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.in.Read(b)
}

// letter is the column of Git's short status for a change from a to b.
func letter(a, b version) string {
	switch {
	case a == b:
		return " "
	case a == version{}:
		return "A"
	case b == version{}:
		return "D"
	case a.mode[:2] != b.mode[:2]:
		return "T"
	}
	return "M"
}

// report builds the changes and the snapshot. A path that is the same in the
// commit, in the index and on disk is part of the snapshot through head.
func (r *reader) report(head, tip string, files map[string]*file, nested []string) (State, error) {
	hash := sha256.New()
	fmt.Fprintf(hash, "%q %q\n", head, tip)
	changes := []contract.Change{}
	seen, hidden := map[string]File{}, map[string]File{}
	for _, name := range nested {
		fmt.Fprintf(hash, "nested %q\n", name)
		changes = append(changes, contract.Change{Status: "??", Path: name})
	}
	removed := map[version][]string{} // Removed in the index, by content.
	var old []string                  // Objects of the commit and the index.
	var paths strings.Builder         // Changed paths, each with a NUL.
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := files[name]
		stages := 0
		for stage := 1; stage < 4; stage++ {
			if f.index[stage] != (version{}) {
				stages |= 1 << (stage - 1)
			}
		}
		index := f.index[0]
		if stages == 0 && f.head == index && index == f.work {
			continue
		}
		if f.isLink() {
			return State{}, Refusal(fmt.Sprintf("changes to submodules are not supported: %.200q", name))
		}
		fmt.Fprintf(hash, "%q %v %v %v %x\n", name, f.head, f.index, f.work, f.sum)
		if inGit(name) { // Git never has such a path in a commit or an index.
			if err := checkPath(name); err != nil {
				return State{}, err
			}
			hidden[name] = File{f.work.mode, f.sum}
			continue
		}
		if f.lfs { // Also a changed .gitattributes that is too large to check.
			return State{}, Refusal(fmt.Sprintf("Git LFS content is not supported: %.200q", name))
		}
		seen[name] = File{f.work.mode, f.sum}
		old = append(old, f.head.id)
		for _, v := range f.index {
			old = append(old, v.id)
		}
		paths.WriteString(name + "\x00")
		switch {
		case stages != 0:
			changes = append(changes, contract.Change{Status: []string{"DD", "AU", "UD", "UA", "DU", "AA", "UU"}[stages-1], Path: name})
		case index == version{}:
			if f.head != (version{}) {
				removed[f.head] = append(removed[f.head], name)
				changes = append(changes, contract.Change{Status: "D ", Path: name})
			}
			if f.work != (version{}) {
				changes = append(changes, contract.Change{Status: "??", Path: name})
			}
		default:
			changes = append(changes, contract.Change{Status: letter(f.head, index) + letter(index, f.work), Path: name})
		}
	}
	// A removal and an addition of the same content in the index are a rename, as
	// "git mv" makes it. Other moves stay two changes.
	renamed := map[string]bool{}
	for i, c := range changes {
		if c.Status[0] != 'A' || c.Status == "AA" || c.Status == "AU" {
			continue
		}
		index := files[c.Path].index[0]
		// All empty files are equal, also one that "git add -N" only names.
		// That one shows as "AM", not as Git's " A".
		if from := removed[index]; len(from) > 0 && index.id != emptyBlob {
			changes[i].Status, changes[i].From = "R"+c.Status[1:], from[0]
			renamed[from[0]], removed[index] = true, from[1:]
		}
	}
	changes = slices.DeleteFunc(changes, func(c contract.Change) bool { return c.Status == "D " && renamed[c.Path] })
	slices.SortStableFunc(changes, func(a, b contract.Change) int { return strings.Compare(a.Path, b.Path) })
	for _, c := range changes {
		if err := checkPath(c.Path); err != nil {
			return State{}, err
		}
		if c.From != "" {
			if err := checkPath(c.From); err != nil {
				return State{}, err
			}
		}
	}
	if err := r.checkPointers(old); err != nil {
		return State{}, err
	}
	if err := r.checkAttributes(head, paths.String()); err != nil {
		return State{}, err
	}
	return State{head, fmt.Sprintf("%x", hash.Sum(nil)), changes, seen, nested, hidden}, nil
}

func checkPath(name string) error {
	if !fs.ValidPath(name) {
		return Refusal(fmt.Sprintf("a change has a path that is not UTF-8: %.200q", name))
	}
	if !contract.IsPath(name) {
		return Refusal(fmt.Sprintf("a change has a path with control or invisible characters: %.200q", name))
	}
	return nil
}

// checkAttributes refuses a changed path that the commit gives to the LFS
// filter. A changed .gitattributes is checked where it is read.
func (r *reader) checkAttributes(head, paths string) error {
	if paths == "" {
		return nil
	}
	out, err := r.run([]byte(paths), "check-attr", "--source="+head, "-z", "--stdin", "filter")
	if err != nil {
		return err
	}
	fields := strings.Split(string(out), "\x00") // path, attribute, value
	for i := 0; i+2 < len(fields); i += 3 {
		if fields[i+2] == "lfs" {
			return Refusal(fmt.Sprintf("Git LFS content is not supported: %.200q", fields[i]))
		}
	}
	return nil
}

// checkPointers refuses a change of an LFS pointer. ids are the objects that a
// change replaces.
func (r *reader) checkPointers(ids []string) error {
	slices.Sort(ids)
	ids = slices.DeleteFunc(slices.Compact(ids), func(id string) bool { return id == "" })
	for chunk := range slices.Chunk(ids, batch) {
		out, err := r.run([]byte(strings.Join(chunk, "\n")+"\n"), "cat-file", "--batch-check")
		if err != nil {
			return err
		}
		var small bytes.Buffer
		for line := range strings.Lines(string(out)) {
			if info := strings.Fields(line); len(info) == 3 { // id type size
				if size, err := strconv.Atoi(info[2]); err == nil && size < maxPointer {
					small.WriteString(info[0] + "\n")
				}
			}
		}
		if out, err = r.run(small.Bytes(), "cat-file", "--batch"); err != nil {
			return err
		}
		for len(out) > 0 {
			header, rest, _ := bytes.Cut(out, []byte{'\n'})
			info := strings.Fields(string(header))
			if len(info) != 3 {
				return io.ErrUnexpectedEOF
			}
			size, err := strconv.Atoi(info[2])
			if err != nil || size >= len(rest) {
				return cmp.Or(err, io.ErrUnexpectedEOF)
			}
			if bytes.HasPrefix(rest[:size], []byte(lfsPointer)) {
				return Refusal("Git LFS content is not supported")
			}
			out = rest[size+1:]
		}
	}
	return nil
}
