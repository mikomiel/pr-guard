// The archive of a workspace is one tar file from which a person restores the
// work with standard tools. It holds loose Git objects, the files on disk, the
// index entries and the deletions. So it needs no Git command that writes.
//
// Only HEAD, the index, the disk and the given commits are saved.

package workspace

import (
	"archive/tar"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/store"
)

// Scan is the secret scan of what an archive holds: the files that are in no
// commit, and the commits. One of the two lists can be empty.
type Scan func(ctx context.Context, files []hook.File, commits []string) error

const errTooLarge = LocalError("the work of the workspace is larger than an archive may be, move or delete large files")

var (
	errArchive  = errors.New("cannot write the archive of the workspace")
	archiveName = regexp.MustCompile(`^archive-[a-z2-7]{26}\.(tar|tmp)$`)
)

// work is what an archive saves.
type work struct {
	Repository, Handle string
	Repo               gitcmd.Repo // With the work tree.
	// Base is a commit of the target branch. A restore needs a clone that has it.
	Base  string
	State State // As the caller confirmed it.
	// Commits are those that only the workspace has.
	Commits []string
	// Published is the tip of the remote branch, or empty.
	Published string
}

type manifest struct {
	Repository string    `json:"repository"`
	Handle     string    `json:"handle"`
	Snapshot   string    `json:"snapshot"`
	Base       string    `json:"base"`
	Head       string    `json:"head"`
	Commits    []string  `json:"commits"`
	Created    time.Time `json:"created"`
}

type saver struct {
	work
	ctx   context.Context
	git   *gitcmd.Runner
	limit int64
	tar   *tar.Writer
	keep  bool        // There is a scan.
	scan  []hook.File // What is in no commit.
}

// saveArchive writes an archive below stateDir and returns its name. The archive
// is complete or absent. A process that is killed can leave a ".tmp" file. scan
// is nil if the operator wants none. It sees the bytes that the archive got, and
// after its error there is no archive.
//
// The archive has what State names, and State names no ignored file. So the caller
// refuses a workspace with ignored files that it cannot create again, as Retire
// does, and looks at the workspace again after the save, before it removes anything.
func saveArchive(ctx context.Context, git *gitcmd.Runner, stateDir string, limit int64, w work, scan Scan) (string, error) {
	hide := func(err error) error { return shown(ctx, errArchive, err) }
	dir, err := openArchives(stateDir)
	if err != nil {
		return "", hide(err)
	}
	defer dir.Close()
	name := "archive-" + strings.ToLower(rand.Text())
	temp := name + ".tmp"
	file, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", hide(err)
	}
	defer dir.Remove(temp) // It is gone after the rename.
	defer file.Close()
	s := &saver{work: w, ctx: ctx, git: git, limit: limit, tar: tar.NewWriter(&limited{file, limit}), keep: scan != nil}
	commits, err := s.write()
	if err != nil {
		return "", hide(err)
	}
	step("written")
	if scan != nil && len(s.scan)+len(commits) > 0 {
		if err := scan(ctx, s.scan, commits); err != nil {
			return "", err // It is the caller's.
		}
	}
	if err := errors.Join(s.tar.Close(), file.Sync(), file.Close()); err != nil {
		return "", hide(err)
	}
	if err := dir.Rename(temp, name+".tar"); err != nil {
		return "", hide(err)
	}
	parent, err := dir.Open(".")
	if err == nil {
		err = errors.Join(parent.Sync(), parent.Close())
	}
	if err != nil {
		dir.Remove(name + ".tar")
		return "", hide(err)
	}
	return name, nil
}

// shown leaves the errors that the caller can act on and hides the others.
func shown(ctx context.Context, generic, err error) error {
	var local LocalError
	var refusal Refusal
	switch {
	case errors.As(err, &local):
		return local
	case errors.As(err, &refusal):
		return refusal
	case errors.Is(err, gitcmd.ErrIndexLocked):
		return gitcmd.ErrIndexLocked
	}
	return Hide(ctx, generic, err)
}

// write adds all parts and returns the commits that the archive holds.
func (s *saver) write() ([]string, error) {
	if outside := s.outside(); len(outside) > 0 {
		return nil, blocked("a nested repository keeps a part of itself elsewhere, which no archive would have, "+
			"move or remove it", outside)
	}
	files := map[string]File{}
	maps.Copy(files, s.State.Files)
	maps.Copy(files, s.State.Hidden)
	var present []string
	for name, file := range files {
		if file.Mode != "" {
			present = append(present, name)
		}
	}
	slices.Sort(present)
	if secrets := credentials(present); len(secrets) > 0 {
		return nil, blocked("a file with the name of a credential file is not archived, move or delete it", secrets)
	}

	// An index entry with the version of the target or of the remote branch
	// holds nothing new, so its name does not count.
	had := map[string]bool{} // Object and path.
	for _, rev := range []string{s.Base, s.Published} {
		if rev == "" {
			continue
		}
		out, err := s.run(nil, 0, "ls-tree", "-r", "-z", "--full-tree", rev)
		if err != nil {
			return nil, err
		}
		for _, record := range fields(out) {
			info, name, _ := strings.Cut(record, "\t") // mode type id
			had[strings.Fields(info)[2]+"\t"+name] = true
		}
	}

	// The index can hold content that neither HEAD nor the disk has. A restore
	// first removes each changed path and then adds what the index had.
	out, err := s.run(nil, 0, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var index strings.Builder
	staged := map[string][]hook.File{} // By object.
	var added []string                 // Paths with a version of the index alone.
	for _, name := range slices.Sorted(maps.Keys(s.State.Files)) {
		fmt.Fprintf(&index, "0 %040d\t%s\x00", 0, name)
	}
	for _, record := range fields(out) {
		info, name, _ := strings.Cut(record, "\t") // mode id stage
		if _, ok := s.State.Files[name]; ok {
			index.WriteString(record + "\x00")
			entry := strings.Fields(info)
			staged[entry[1]] = append(staged[entry[1]], hook.File{Path: name, Mode: entry[0]})
			if !had[entry[1]+"\t"+name] {
				added = append(added, name)
			}
		}
	}

	if secrets := credentials(added); len(secrets) > 0 {
		return nil, blocked("the index has a file with the name of a credential file, which is not archived, "+
			"take it out with git restore --staged", secrets)
	}

	heads := append([]string{s.State.Head}, s.Commits...)
	local := append(slices.Clone(heads), "--not", s.Base)
	out, err = s.run(nil, 0, append([]string{"rev-list"}, local...)...)
	if err != nil {
		return nil, err
	}
	commits := strings.Fields(string(out))
	if s.Published != "" {
		local = append(local, s.Published)
	}
	// A name in a commit counts also if a later commit removed the file. Of a
	// merge, only what no parent has counts: the rest is in a parent.
	log := []string{"log", "--diff-filter=d", "--no-renames", "--diff-merges=combined", "--root", "--full-history"}
	out, err = s.run(nil, 0, slices.Concat(log, []string{"-z", "--format=", "--name-only"}, local)...)
	if err != nil {
		return nil, err
	}
	// Git starts the first name of each commit with a line end.
	var logged []string
	for _, name := range fields(out) {
		logged = append(logged, strings.TrimPrefix(name, "\n"))
	}
	if secrets := credentials(logged); len(secrets) > 0 {
		out, err = s.run(nil, 0, slices.Concat(log, []string{"--name-only", "--format=%H"}, local,
			[]string{"--", ":(literal)" + secrets[0]})...)
		if err != nil {
			return nil, err
		}
		id, _, _ := strings.Cut(string(out), "\n")
		return nil, blocked(fmt.Sprintf("the commit %.64s, which is only here, has a file with the name of a "+
			"credential file, which is not archived, ask the operator", id), secrets)
	}

	for _, dir := range []string{"objects/", "files/"} {
		if err := s.tar.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir, Mode: 0o700}); err != nil {
			return nil, err
		}
	}
	if err := s.objects(heads, staged); err != nil {
		return nil, err
	}
	for _, name := range present {
		if err := s.file(name, files[name]); err != nil {
			return nil, err
		}
	}
	// The restore removes these with "rm", which follows links. So only paths of
	// HEAD are listed: the checkout creates them, and none is below a link.
	out, err = s.run(nil, 0, "ls-tree", "-r", "-z", "--name-only", "--full-tree", s.State.Head)
	if err != nil {
		return nil, err
	}
	var gone strings.Builder
	for _, name := range fields(out) {
		if file, ok := s.State.Files[name]; ok && file.Mode == "" {
			gone.WriteString(name + "\x00")
		}
	}
	raw, err := json.Marshal(manifest{s.Repository, s.Handle, s.State.Snapshot, s.Base, s.State.Head, s.Commits, time.Now().UTC()})
	if err != nil {
		return nil, err
	}
	for _, part := range [][2]string{{"head", s.State.Head + "\n"}, {"index", index.String()},
		{"deleted", gone.String()}, {"manifest.json", string(raw)}} {
		if err := s.add(part[0], 0o600, []byte(part[1])); err != nil {
			return nil, err
		}
	}
	return commits, nil
}

// objects adds, as loose objects, what heads have and Base does not, and what
// the index names.
func (s *saver) objects(heads []string, staged map[string][]hook.File) error {
	out, err := s.run(nil, 0, slices.Concat([]string{"rev-list", "--objects"}, heads, []string{"--not", s.Base})...)
	if err != nil {
		return err
	}
	ids := slices.Collect(maps.Keys(staged))
	for line := range strings.Lines(string(out)) {
		id, _, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		ids = append(ids, id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return nil
	}
	out, err = s.run([]byte(strings.Join(ids, "\n")+"\n"), 0, "cat-file", "--batch-check")
	if err != nil {
		return err
	}
	// One call reads several objects, but not more than memory holds well.
	var chunk strings.Builder
	var total, size int64
	flush := func() error {
		if chunk.Len() == 0 {
			return nil
		}
		// The second term is room for the header lines.
		out, err := s.run([]byte(chunk.String()), int(size)+3*chunk.Len(), "cat-file", "--batch")
		for err == nil && len(out) > 0 {
			header, rest, _ := bytes.Cut(out, []byte{'\n'})
			info := strings.Fields(string(header)) // id type size
			if len(info) != 3 {
				return io.ErrUnexpectedEOF
			}
			n, bad := strconv.Atoi(info[2])
			if bad != nil || n >= len(rest) {
				return io.ErrUnexpectedEOF
			}
			for _, file := range staged[info[0]] {
				if s.keep {
					file.Content = bytes.Clone(rest[:n])
					s.scan = append(s.scan, file)
				}
			}
			err, out = s.object(info[0], info[1], rest[:n]), rest[n+1:]
		}
		chunk.Reset()
		size = 0
		return err
	}
	for line := range strings.Lines(string(out)) {
		info := strings.Fields(line)
		switch {
		// "git add -N" names the empty blob, which the clone need not have.
		case len(info) == 2 && info[0] == emptyBlob:
			if err := s.object(emptyBlob, "blob", nil); err != nil {
				return err
			}
			continue
		case len(info) != 3:
			return errors.New("an object is missing")
		}
		n, err := strconv.ParseInt(info[2], 10, 64)
		if err != nil || n > s.limit-total {
			return errTooLarge
		}
		total += n
		if size+n > 8<<20 {
			if err := flush(); err != nil {
				return err
			}
		}
		chunk.WriteString(info[0] + "\n")
		size += n
	}
	return flush()
}

func (s *saver) object(id, kind string, content []byte) error {
	var packed bytes.Buffer
	z := zlib.NewWriter(&packed)
	fmt.Fprintf(z, "%s %d\x00", kind, len(content))
	z.Write(content)
	if err := z.Close(); err != nil {
		return err
	}
	return s.add("objects/"+id[:2]+"/"+id[2:], 0o400, packed.Bytes())
}

func (s *saver) add(name string, mode int64, content []byte) error {
	if err := s.tar.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(content))}); err != nil {
		return err
	}
	_, err := s.tar.Write(content)
	return err
}

// file adds a file or a link only with the content that the snapshot saw.
func (s *saver) file(name string, want File) error {
	step("reading " + name)
	if err := s.ctx.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.Repo.WorkTree)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil {
		return errChanged
	}
	header := &tar.Header{Name: "files/" + name, Mode: 0o644, ModTime: info.ModTime()}
	sum := sha256.New()
	var content bytes.Buffer
	if want.Mode == "120000" {
		header.Typeflag, header.Mode = tar.TypeSymlink, 0o777
		if header.Linkname, err = root.Readlink(name); err != nil {
			return errChanged
		}
		io.WriteString(io.MultiWriter(sum, &content), header.Linkname)
		err = s.tar.WriteHeader(header)
	} else {
		// Without O_NONBLOCK, a pipe that replaced the file would block.
		f, openErr := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if openErr != nil {
			return errChanged
		}
		defer f.Close()
		if now, err := f.Stat(); err != nil || !info.Mode().IsRegular() || !os.SameFile(info, now) {
			return errChanged
		}
		if want.Mode == "100755" {
			header.Mode = 0o755
		}
		if header.Size = info.Size(); header.Size > s.limit {
			return errTooLarge
		}
		if err = s.tar.WriteHeader(header); err == nil {
			out := []io.Writer{s.tar, sum}
			if s.keep {
				out = append(out, &content)
			}
			_, err = io.CopyN(io.MultiWriter(out...), f, header.Size)
		}
	}
	if errors.Is(err, io.EOF) || err == nil && [sha256.Size]byte(sum.Sum(nil)) != want.Sum {
		return errChanged
	}
	if s.keep {
		s.scan = append(s.scan, hook.File{Path: name, Mode: want.Mode, Content: content.Bytes()})
	}
	return err
}

// run runs Git. max is the output limit, zero for that of gitcmd.
func (s *saver) run(stdin []byte, max int, args ...string) ([]byte, error) {
	return s.git.Run(s.ctx, gitcmd.Command{Repo: s.Repo, Args: args, Stdin: stdin, MaxOutput: max})
}

// fields splits the output of a command with -z.
func fields(out []byte) []string {
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })
}

// outside returns the paths by which a nested repository points out of its
// ".git": a ".git" that is no directory, a link, or a file that names another
// directory.
func (s *saver) outside() []string {
	var found []string
	for name, file := range s.State.Hidden {
		for _, git := range s.State.Nested {
			rest, inside := strings.CutPrefix(name, git+"/")
			if name == git || inside && (file.Mode == "120000" || strings.EqualFold(rest, "commondir") ||
				strings.EqualFold(rest, "objects/info/alternates")) {
				found = append(found, name)
			}
		}
	}
	slices.Sort(found)
	return found
}

// credentials returns the names that are those of credential files.
func credentials(names []string) []string {
	found := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !credential(name) })
	slices.Sort(found)
	return slices.Compact(found)
}

// credential reports whether the name of a file is one that holds secrets.
func credential(name string) bool {
	base := strings.ToLower(path.Base(name))
	switch base {
	case ".env.example", ".env.sample", ".env.template": // Usual templates.
		return false
	case ".env", ".netrc", ".npmrc", ".pypirc", ".git-credentials", "credentials", "credentials.json",
		"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519":
		return true
	}
	return strings.HasPrefix(base, ".env.") || slices.Contains([]string{".pem", ".key", ".p12", ".pfx"}, path.Ext(base))
}

// limited fails a write that would make the archive larger than its limit.
type limited struct {
	out  io.Writer
	left int64
}

func (c *limited) Write(b []byte) (int, error) {
	if int64(len(b)) > c.left {
		return 0, errTooLarge
	}
	c.left -= int64(len(b))
	return c.out.Write(b)
}

// openArchives opens the private directory of the archives.
func openArchives(stateDir string) (*os.Root, error) {
	state, err := store.OpenRoot(stateDir)
	if err != nil {
		return nil, err
	}
	state.Close()
	return store.OpenRoot(filepath.Join(stateDir, "archives"))
}

// Expire removes the archives that are older than age, also what a killed save
// left. age must be longer than a save takes. It touches only regular files with
// the name of an archive. An archive that an unfinished removal names stays, and
// if a record cannot be read, so does each one.
func Expire(stateDir string, age time.Duration) error {
	if age <= 0 {
		return errArchive
	}
	held, err := heldArchives(stateDir)
	if err != nil {
		return errArchive
	}
	dir, err := openArchives(stateDir)
	if err != nil {
		return errArchive
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return errArchive
	}
	var failed error
	for _, entry := range entries {
		if !archiveName.MatchString(entry.Name()) || !entry.Type().IsRegular() || held[entry.Name()] {
			continue
		}
		info, err := entry.Info()
		if err == nil && time.Since(info.ModTime()) > age {
			err = dir.Remove(entry.Name())
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = errArchive
		}
	}
	return failed
}

// heldArchives returns the file names of the archives that a removal which is
// not finished names, in any workspace.
func heldArchives(stateDir string) (map[string]bool, error) {
	records, err := store.Open(stateDir, recordKind)
	if err != nil {
		return nil, err
	}
	defer records.Close()
	handles, err := records.Names()
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, handle := range handles {
		entry, err := load(records, handle)
		switch {
		case errors.Is(err, fs.ErrNotExist): // Removed since Names.
		case err != nil:
			return nil, err
		case entry.Removal != nil:
			for _, k := range entry.Removal.Kept {
				if k.Kind == contract.KeptArchive {
					held[k.Name+".tar"] = true
				}
			}
		}
	}
	return held, nil
}
