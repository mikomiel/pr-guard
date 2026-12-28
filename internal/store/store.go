// Package store keeps records and locks in the state directory, which must be on
// a local file system. It knows nothing about leases or claims. Its errors hold
// no path and nothing of a record.
package store

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
)

const maxRecord = 1 << 20

// Tests replace these calls.
var (
	lockFile   = flock
	fsync      = (*os.File).Sync
	openParent = os.OpenRoot
)

// ErrBusy means that another process, or another call, holds the lock.
var ErrBusy = errors.New("the lock is held")

// ErrTaken means that a record or a lock file already has the name.
var ErrTaken = errors.New("the name was used before")

var (
	errPath   = errors.New("the state directory needs a clean absolute path")
	errName   = errors.New("the name of a record is not allowed")
	errUnsafe = errors.New("a state file or directory is a link, has another type, or another user can change it")
	errRecord = errors.New("cannot use a record: damaged, too large or of an unknown version")
	errIO     = errors.New("cannot use the state directory")
	errLock   = errors.New("the lock is closed or its file was replaced")
)

// Dir is one directory of records and their locks, below the state directory.
type Dir struct{ root *os.Root }

type envelope struct {
	Version int            `json:"version"`
	Data    jsontext.Value `json:"data"`
}

// Open opens the directory kind below the state directory path and creates both
// if they are missing. It syncs parent directory entries even when the
// directories already exist so an interrupted creation is recovered before
// callers rely on durability. When the parent of path is traversable-only (for
// example mode 0711), Open still opens an existing state directory via
// openExistingTraverse and syncs path itself for kind. kind is a fixed name.
func Open(path, kind string) (*Dir, error) {
	if !contract.IsAlias(kind) {
		return nil, errPath
	}
	// The checks of path and kind are the same, each below its parent.
	state, err := OpenRoot(path)
	if err != nil {
		return nil, err
	}
	defer state.Close()
	root, err := openDir(state, kind)
	if err != nil {
		return nil, err
	}
	return &Dir{root}, nil
}

// OpenExisting opens an already-existing directory kind below path with the
// checks of the state directory, without creating directories or syncing their
// parents. It supports traversable-only (for example mode 0711) parents of path
// and returns fs.ErrNotExist if path or kind does not exist.
func OpenExisting(path, kind string) (*Dir, error) {
	if !contract.IsAlias(kind) {
		return nil, errPath
	}
	state, err := OpenExistingRoot(path)
	if err != nil {
		return nil, err
	}
	defer state.Close()
	root, err := openExistingInParent(state, kind)
	if err != nil {
		return nil, err
	}
	return &Dir{root}, nil
}

// OpenRoot opens the directory path with the checks of the state directory and
// creates it if it is missing. It syncs the parent directory even for an
// existing entry so an interrupted creation is recovered. When the parent
// denies directory reads (for example mode 0711), OpenRoot falls back to
// opening an existing path via openExistingTraverse and returns errIO if path
// does not exist.
func OpenRoot(path string) (*os.Root, error) {
	if err := checkSystem(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errPath
	}
	parent, err := openParent(filepath.Dir(path))
	switch {
	case errors.Is(err, fs.ErrPermission):
		root, err := openExistingTraverse(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errIO
		}
		return root, err
	case err != nil:
		return nil, errIO
	}
	defer parent.Close()
	return openDir(parent, filepath.Base(path))
}

// OpenExistingRoot opens an existing directory path with the checks of the
// state directory, without creating it or syncing its parent. It falls back to
// a traversable open when the parent denies directory reads (for example mode
// 0711). It returns fs.ErrNotExist if path does not exist.
func OpenExistingRoot(path string) (*os.Root, error) {
	if err := checkSystem(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errPath
	}
	parent, err := openParent(filepath.Dir(path))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fs.ErrNotExist
	case errors.Is(err, fs.ErrPermission):
		return openExistingTraverse(path)
	case err != nil:
		return nil, errIO
	}
	defer parent.Close()
	return openExistingInParent(parent, filepath.Base(path))
}

func openExistingInParent(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fs.ErrNotExist
	case err != nil || !info.IsDir():
		return nil, errUnsafe
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, errIO
	}
	if info, err := root.Stat("."); err != nil || !trusted(info) {
		root.Close()
		return nil, errUnsafe
	}
	return root, nil
}

// openExistingTraverse opens an existing directory when its parent allows
// traversal but not listing/opening (for example mode 0711).
func openExistingTraverse(path string) (*os.Root, error) {
	if path == filepath.Dir(path) {
		return nil, errUnsafe
	}
	before, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fs.ErrNotExist
	case err != nil:
		return nil, errIO
	case !before.IsDir() || !trusted(before):
		return nil, errUnsafe
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, errIO
	}
	stat, err := root.Stat(".")
	if err != nil || !stat.IsDir() || !trusted(stat) || !os.SameFile(before, stat) {
		root.Close()
		return nil, errUnsafe
	}
	after, err := os.Lstat(path)
	if err != nil || !after.IsDir() || !os.SameFile(after, stat) {
		root.Close()
		return nil, errUnsafe
	}
	return root, nil
}

func openDir(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, errIO
	}
	// Sync also an old entry: the process that made it can have died first.
	if err := syncDir(parent); err != nil {
		return nil, err
	}
	root, err := openExistingInParent(parent, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errIO
	}
	return root, err
}

func syncDir(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return errIO
	}
	defer f.Close()
	if fsync(f) != nil {
		return errIO
	}
	return nil
}

// Close closes the directory. Locks that were taken stay held.
func (d *Dir) Close() error { return d.root.Close() }

// open opens a regular file that only this user or root can change. The error
// is fs.ErrNotExist only if nothing has the name and flag does not create it.
func (d *Dir) open(name string, flag int) (*os.File, error) {
	// os.Root follows a link inside the directory, so look at the name first.
	switch info, err := d.root.Lstat(name); {
	case errors.Is(err, fs.ErrNotExist) && flag&os.O_CREATE == 0:
		return nil, fs.ErrNotExist
	case err == nil && !info.Mode().IsRegular():
		return nil, errUnsafe
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, errIO
	}
	f, err := d.openFile(name, flag)
	switch {
	case errors.Is(err, fs.ErrNotExist) && flag&os.O_CREATE == 0: // Removed since Lstat.
		return nil, fs.ErrNotExist
	case err != nil:
		return nil, errIO
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || !trusted(info) || links(info) > 1 {
		f.Close()
		return nil, errUnsafe
	}
	return f, nil
}

// openFile never gives os.Root O_CREATE without O_EXCL: on macOS that open can
// fail with ENOENT while another call makes the same file.
func (d *Dir) openFile(name string, flag int) (*os.File, error) {
	if flag&os.O_CREATE != 0 {
		f, err := d.root.OpenFile(name, flag|os.O_EXCL, 0o600)
		if !errors.Is(err, fs.ErrExist) {
			return f, err
		}
		flag &^= os.O_CREATE
	}
	return d.root.OpenFile(name, flag, 0o600)
}

// Read decodes the record name into v, a pointer to a new zero struct. A field
// that the record lacks stays zero, so the caller checks the fields that it
// needs. version is 1 or higher. Only the error fs.ErrNotExist means that there
// is no record. After any other error, do not use v and change nothing. Read
// needs no lock.
func (d *Dir) Read(name string, version int, v any) error {
	if !contract.IsAlias(name) {
		return errName
	}
	f, err := d.open(name+".json", os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil {
		return errIO
	}
	var record envelope
	strict := jsonv2.RejectUnknownMembers(true)
	if version < 1 || len(raw) > maxRecord || jsonv2.Unmarshal(raw, &record, strict) != nil ||
		record.Version != version || record.Data.Kind() != '{' ||
		jsonv2.Unmarshal(record.Data, v, strict) != nil {
		return errRecord
	}
	return nil
}

// Names returns the names of all records, sorted. A name can be unreadable.
func (d *Dir) Names() ([]string, error) {
	entries, err := fs.ReadDir(d.root.FS(), ".")
	if err != nil {
		return nil, errIO
	}
	var names []string
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".json"); ok && contract.IsAlias(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// Lock is the right to replace one record. The operating system holds it while a
// process has the file of File open, also after the process that took it died.
// A Lock is for one goroutine: do not call Write or Close while a Write runs.
type Lock struct {
	dir  *Dir
	name string
	file *os.File
}

// Lock takes the lock of name without waiting, and returns ErrBusy if it is
// held. The record need not exist. The lock file stays for later calls.
func (d *Dir) Lock(name string) (*Lock, error) {
	if !contract.IsAlias(name) {
		return nil, errName
	}
	f, err := d.open(name+".lock", os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	l := &Lock{d, name, f}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	// Someone can have replaced the file before it was locked.
	if !l.current() {
		f.Close()
		return nil, ErrBusy
	}
	return l, nil
}

// Reserve is Lock for a name that was never used. It returns ErrTaken if a
// record or a lock file has the name.
func (d *Dir) Reserve(name string) (*Lock, error) {
	if !contract.IsAlias(name) {
		return nil, errName
	}
	switch _, err := d.root.Lstat(name + ".json"); {
	case err == nil:
		return nil, ErrTaken
	case !errors.Is(err, fs.ErrNotExist):
		return nil, errIO
	}
	f, err := d.root.OpenFile(name+".lock", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case errors.Is(err, fs.ErrExist):
		return nil, ErrTaken
	case err != nil || f.Close() != nil:
		return nil, errIO
	}
	return d.Lock(name)
}

// Remove deletes the record, if there is one. The lock file stays, so Reserve
// never gives the name again.
func (l *Lock) Remove() error {
	if !l.current() {
		return errLock
	}
	if err := l.dir.root.Remove(l.name + ".json"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errIO
	}
	return syncDir(l.dir.root)
}

func (l *Lock) current() bool {
	held, err1 := l.file.Stat()
	named, err2 := l.dir.root.Lstat(l.name + ".lock")
	return err1 == nil && err2 == nil && os.SameFile(held, named)
}

// File is for exec.Cmd.ExtraFiles: the child then holds the lock until it and
// the processes that got the file from it have ended. Other children do not get
// the file.
func (l *Lock) File() *os.File { return l.file }

// Close gives up this process's part of the lock. A child that has the file
// keeps the lock. Keep l until the write ends: an unused one can be closed.
// While this process starts any child, the lock can stay busy for a moment
// after Close. So hold one Lock for a whole write.
func (l *Lock) Close() error { return l.file.Close() }

// Write replaces the record with v, a struct. A process that is killed leaves
// the old record or the new one. After an error, it can be either. Write does not
// look at the old content: first Read under this lock, and do not write after an
// error other than fs.ErrNotExist.
func (l *Lock) Write(version int, v any) error {
	data, err := jsonv2.Marshal(v)
	if err != nil || jsontext.Value(data).Kind() != '{' {
		return errRecord
	}
	raw, err := jsonv2.Marshal(envelope{version, data})
	if version < 1 || err != nil || len(raw) > maxRecord {
		return errRecord
	}
	if !l.current() {
		return errLock
	}
	d, target, temp := l.dir, l.name+".json", l.name+".tmp"
	// A record that Read refuses for its file is not replaced.
	switch old, err := d.open(target, os.O_RDONLY); {
	case err == nil:
		old.Close()
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	// Only the holder of the lock uses temp, so a leftover is from a dead one.
	if err := d.root.Remove(temp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errIO
	}
	f, err := d.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errIO
	}
	_, err = f.Write(raw)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return errIO
	}
	if d.root.Rename(temp, target) != nil {
		return errIO
	}
	return syncDir(d.root)
}
