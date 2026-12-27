package workspace

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Tests replace these.
var (
	procRoot = "/proc"
	readDir  = os.ReadDir
	readLink = os.Readlink
	statLink = os.Stat
)

var processes = func() ([]int, error) {
	entries, err := os.ReadDir(procRoot)
	var pids []int
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids, err
}

// programs reads /proc. Processes that it does not list are not seen.
func (l *look) programs() (int, error) {
	pids, err := processes()
	// A list without this process is not from a mounted /proc.
	if err != nil || !slices.Contains(pids, os.Getpid()) {
		return 0, errUseUnknown
	}
	count := 0
	var unknown error
	for _, pid := range pids {
		if err := l.spend(); err != nil {
			return count, err
		}
		if pid == os.Getpid() {
			continue
		}
		dir := procRoot + "/" + strconv.Itoa(pid)
		used, err := l.process(dir)
		// A process that changes its user is closed until it runs its program.
		for try := 0; !used && err != nil && try < 5 && l.spend() == nil; try++ {
			time.Sleep(20 * time.Millisecond)
			used, err = l.process(dir)
		}
		switch {
		case used:
			count++
		case err != nil: // It names the entry of /proc.
			unknown = fmt.Errorf("%w: %w", errUseUnknown, err)
		}
	}
	return count, unknown
}

// process looks at the process of dir. After the end of its main thread dir
// shows nothing, while other threads can go on, so each of them is read too.
func (l *look) process(dir string) (bool, error) {
	dirs := []string{dir}
	var failed error
	if _, err := readLink(dir + "/cwd"); err != nil && gone(err) {
		tasks, err := readDir(dir + "/task")
		if err != nil && !gone(err) {
			failed = err
		}
		for _, task := range tasks {
			dirs = append(dirs, dir+"/task/"+task.Name())
		}
	}
	for _, d := range dirs {
		used, err := l.uses(d)
		if used {
			return true, nil
		}
		if err != nil && !harmless(d, err) {
			failed = err
		}
	}
	return false, failed
}

// uses reports whether the process or thread of dir has one of the files. An entry that
// cannot be read does not stop the look at the others.
func (l *look) uses(dir string) (bool, error) {
	var failed error
	keep := func(err error) {
		if failed == nil && err != nil && !gone(err) {
			failed = err
		}
	}
	type procLink struct {
		path string
		isFD bool
	}
	links := []procLink{
		{path: dir + "/cwd"},
		{path: dir + "/root"},
		{path: dir + "/exe"},
	}
	open, err := readDir(dir + "/fd")
	keep(err)
	for _, entry := range open {
		links = append(links, procLink{path: dir + "/fd/" + entry.Name(), isFD: true})
	}
	for _, link := range links {
		if err := l.spend(); err != nil {
			return false, err
		}
		target, err := readLink(link.path)
		if err != nil {
			keep(err)
			continue
		}
		if target == l.path || l.below(target) {
			return true, nil
		}
		// Stat goes to the file itself, also in another mount namespace.
		info, err := statLink(link.path)
		if err != nil {
			if link.isFD && fdStatIgnored(err) {
				continue
			}
			keep(err)
			continue
		}
		if id, ok := idOf(info); ok && l.files[id] {
			return true, nil
		}
	}
	// A mapped file needs no open descriptor.
	maps, err := os.Open(dir + "/maps")
	if err != nil {
		keep(err)
		return false, failed
	}
	defer maps.Close()
	lines := bufio.NewScanner(maps)
	for lines.Scan() {
		if err := l.spend(); err != nil {
			return false, err
		}
		if l.mapped(lines.Text()) {
			return true, nil
		}
	}
	keep(lines.Err())
	return false, failed
}

// mapped reads a line of maps: range, mode, offset, major:minor, inode, path.
func (l *look) mapped(line string) bool {
	var fields [5]string
	for i := range fields {
		fields[i], line, _ = strings.Cut(strings.TrimLeft(line, " "), " ")
	}
	name := strings.TrimLeft(line, " ")
	major, minor, _ := strings.Cut(fields[3], ":")
	high, err1 := strconv.ParseUint(major, 16, 32)
	low, err2 := strconv.ParseUint(minor, 16, 32)
	ino, err3 := strconv.ParseUint(fields[4], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	dev := (low&0xff | (high&0xfff)<<8 | (low&^0xff)<<12) & devBits
	// Some file systems show another device here than stat does. The path
	// finds the file then. Without a file, the inode is 0.
	return ino != 0 && l.files[fileID{dev, ino}] || l.below(name)
}

func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func fdStatIgnored(err error) bool {
	return errors.Is(err, fs.ErrPermission) ||
		errors.Is(err, syscall.ESTALE) ||
		errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.ENOTCONN)
}

// harmless reports whether a process that could not be read has ended since, or
// is closed to this user, which its cwd shows. The kernel closes a process of
// another user, one that is not dumpable, such as ssh-agent, and one with a
// capability that this process lacks, such as "systemd --user". That is a limit
// of the check: without it, no workspace would be free on most systems.
func harmless(dir string, failed error) bool {
	if !errors.Is(failed, fs.ErrPermission) {
		return false
	}
	_, err := readLink(dir + "/cwd")
	return errors.Is(err, fs.ErrPermission) || err != nil && gone(err)
}
