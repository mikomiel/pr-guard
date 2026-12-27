//go:build linux || darwin

package workspace

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var errUseUnknown = errors.New("cannot see whether a program uses the files of the workspace")

// Tests replace these.
var (
	useLimit   = 30 * time.Second
	useEntries = 1 << 21 // Files of the workspace and entries of processes together.
)

// fileID names a file without its path.
type fileID struct{ dev, ino uint64 }

// devBits are the bits of a device that every system shows. Some extend its sign.
const devBits = 1<<32 - 1

func idOf(info fs.FileInfo) (fileID, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{uint64(stat.Dev) & devBits, stat.Ino}, true
}

// look is one search for the programs that use a workspace.
type look struct {
	ctx   context.Context
	files map[fileID]bool // The directory and all that is in it.
	path  string          // Of the directory, without links.
	left  int
}

func (l *look) spend() error {
	if l.left--; l.left < 0 || l.ctx.Err() != nil {
		return errUseUnknown
	}
	return nil
}

// below reports a path in the directory. It finds a file that was made after the
// walk, or that has no name now. The text of a path counts only towards "used".
func (l *look) below(name string) bool { return strings.HasPrefix(name, l.path+"/") }

// inUse returns how many other programs use the directory dir, which is at path,
// or a file in it. It is free only with 0 and no error. It signals no program.
//
// Only this process is left out. Every child of a request ran under
// internal/procgroup, which has ended it, and one that left its group counts.
func inUse(ctx context.Context, path string, dir fs.FileInfo) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, useLimit)
	defer cancel()
	l := &look{ctx: ctx, files: map[fileID]bool{}, left: useEntries}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return 0, errUseUnknown
	}
	l.path = resolved
	// Any error ends the walk: a tree that changes under it is not free.
	err = filepath.WalkDir(resolved, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := l.spend(); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		id, ok := idOf(info)
		if !ok || name == resolved && !os.SameFile(info, dir) {
			return errUseUnknown
		}
		l.files[id] = true
		return nil
	})
	if err != nil {
		return 0, errUseUnknown
	}
	return l.programs()
}

// lsofPrograms counts the processes of "lsof -F pfDin" output that have one of the
// files, or a path in the directory. Output without this process is not a complete list.
func (l *look) lsofPrograms(output []byte, skip int) (int, error) {
	var pid int
	var dev, ino uint64
	var hasDev, hasIno, sawSelf bool
	found := map[int]bool{}
	for line := range bytes.Lines(output) {
		if err := l.spend(); err != nil {
			return len(found), err
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		if len(line) == 0 {
			continue
		}
		value := string(line[1:])
		var err error
		switch line[0] {
		case 'p':
			if pid, err = strconv.Atoi(value); err != nil {
				return len(found), errUseUnknown
			}
			sawSelf = sawSelf || pid == os.Getpid()
			hasDev, hasIno = false, false
		case 'f':
			hasDev, hasIno = false, false
		case 'D':
			dev, err = strconv.ParseUint(value, 0, 64)
			hasDev = err == nil
		case 'i': // Not a number for what is not a file.
			ino, err = strconv.ParseUint(value, 10, 64)
			hasIno = err == nil
		}
		used := hasDev && hasIno && l.files[fileID{dev & devBits, ino}]
		if line[0] == 'n' { // lsof escapes bytes as Go does, but not a quote.
			name, err := strconv.Unquote(`"` + strings.ReplaceAll(value, `"`, `\"`) + `"`)
			used = used || err == nil && l.below(name)
		}
		if used && pid != os.Getpid() && pid != skip {
			found[pid] = true
		}
	}
	if !sawSelf {
		return len(found), errUseUnknown
	}
	return len(found), nil
}

// capped keeps at most left bytes and takes the rest without an error. The
// buffer is not embedded: its other ways to write would pass the limit.
type capped struct {
	kept bytes.Buffer
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	if c.left -= len(p); c.left >= 0 {
		c.kept.Write(p)
	}
	return len(p), nil
}
