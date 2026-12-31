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
	procRoot  = "/proc"
	readDir   = os.ReadDir
	readLink  = os.Readlink
	readFile  = os.ReadFile
	statLink  = os.Stat
	selfMount = workspaceMount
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
	var mounts wsMounts
	for _, pid := range pids {
		if err := l.spend(); err != nil {
			return count, err
		}
		if pid == os.Getpid() {
			continue
		}
		dir := procRoot + "/" + strconv.Itoa(pid)
		used, err := l.process(dir, &mounts)
		// A process that changes its user is closed until it runs its program.
		for try := 0; !used && err != nil && try < 5 && l.spend() == nil; try++ {
			time.Sleep(20 * time.Millisecond)
			used, err = l.process(dir, &mounts)
		}
		switch {
		case used:
			callInUseBy(l.ctx, pid)
			count++
		case err != nil: // It names the entry of /proc.
			unknown = fmt.Errorf("%w: %w", errUseUnknown, err)
		}
	}
	return count, unknown
}

// process looks at the process of dir. After the end of its main thread dir
// shows nothing, while other threads can go on, so each of them is read too.
func (l *look) process(dir string, mounts *wsMounts) (bool, error) {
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
		used, err := l.uses(d, mounts)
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
func (l *look) uses(dir string, mounts *wsMounts) (bool, error) {
	var failed error
	keep := func(err error) {
		if failed == nil && err != nil && !gone(err) {
			failed = err
		}
	}
	type procLink struct {
		path string
		fd   string
	}
	links := []procLink{
		{path: dir + "/cwd"},
		{path: dir + "/root"},
		{path: dir + "/exe"},
	}
	open, err := readDir(dir + "/fd")
	keep(err)
	for _, entry := range open {
		links = append(links, procLink{path: dir + "/fd/" + entry.Name(), fd: entry.Name()})
	}
	var (
		procMounts       map[int64]mountEntry
		procMountsLoaded bool
	)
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
			if link.fd != "" && fdStatIgnored(err) {
				if !mounts.loaded {
					*mounts = l.loadWorkspaceMounts()
				}
				if !mounts.known {
					keep(err)
					continue
				}
				if !procMountsLoaded {
					procMountsLoaded = true
					if data, merr := readFile(dir + "/mountinfo"); merr == nil {
						procMounts = parseMountInfo(data)
					}
				}
				if len(procMounts) == 0 {
					keep(err)
					continue
				}
				fdinfo, ferr := readFile(dir + "/fdinfo/" + link.fd)
				if ferr != nil {
					keep(err)
					continue
				}
				mntID, hasMntID, ino, hasIno := parseFDInfo(fdinfo)
				if !hasMntID {
					keep(err)
					continue
				}
				entry, found := procMounts[mntID]
				if !found {
					keep(err)
					continue
				}
				if hasIno && l.files[fileID{entry.dev, ino}] {
					return true, nil
				}
				if mounts.devs[entry.dev] {
					keep(err)
					continue
				}
				if (mounts.fs == "overlay" && !isRemoteOrFuseFS(entry.fstype)) || (isRemoteOrFuseFS(mounts.fs) && isRemoteOrFuseFS(entry.fstype)) {
					keep(err)
					continue
				}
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
	dev, ok := parseDev(fields[3], 16)
	ino, err := strconv.ParseUint(fields[4], 10, 64)
	if !ok || err != nil {
		return false
	}
	// Some file systems show another device here than stat does. The path
	// finds the file then. Without a file, the inode is 0.
	return ino != 0 && l.files[fileID{dev, ino}] || l.below(name)
}

func packDev(major, minor uint64) uint64 {
	return (minor&0xff | (major&0xfff)<<8 | (minor&^0xff)<<12) & devBits
}

func parseDev(raw string, base int) (uint64, bool) {
	major, minor, ok := strings.Cut(raw, ":")
	if !ok {
		return 0, false
	}
	high, err1 := strconv.ParseUint(major, base, 32)
	low, err2 := strconv.ParseUint(minor, base, 32)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return packDev(high, low), true
}

type wsMounts struct {
	devs   map[uint64]bool
	fs     string
	known  bool
	loaded bool
}

func (l *look) loadWorkspaceMounts() wsMounts {
	wsDev, wsFS, ok := selfMount(l.path)
	if !ok {
		return wsMounts{loaded: true}
	}
	devs := map[uint64]bool{wsDev: true}
	for id := range l.files {
		devs[id.dev] = true
	}
	return wsMounts{devs: devs, fs: wsFS, known: true, loaded: true}
}

type mountEntry struct {
	dev    uint64
	fstype string
}

func workspaceMount(path string) (dev uint64, fstype string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", false
	}
	defer f.Close()
	fdinfo, err := readFile(procRoot + "/self/fdinfo/" + strconv.Itoa(int(f.Fd())))
	if err != nil {
		return 0, "", false
	}
	mntID, hasMntID, _, _ := parseFDInfo(fdinfo)
	if !hasMntID {
		return 0, "", false
	}
	data, err := readFile(procRoot + "/self/mountinfo")
	if err != nil {
		return 0, "", false
	}
	entry, found := parseMountInfo(data)[mntID]
	if !found {
		return 0, "", false
	}
	return entry.dev, entry.fstype, true
}

func parseMountInfo(data []byte) map[int64]mountEntry {
	mounts := map[int64]mountEntry{}
	for line := range strings.Lines(string(data)) {
		before, after, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		fields := strings.Fields(before)
		afterFields := strings.Fields(after)
		if len(fields) < 3 || len(afterFields) < 1 {
			continue
		}
		id, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		dev, ok := parseDev(fields[2], 10)
		if !ok {
			continue
		}
		mounts[id] = mountEntry{dev: dev, fstype: afterFields[0]}
	}
	return mounts
}

func parseFDInfo(data []byte) (mntID int64, hasMntID bool, ino uint64, hasIno bool) {
	for line := range strings.Lines(string(data)) {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "mnt_id":
			if id, err := strconv.ParseInt(val, 10, 64); err == nil {
				mntID, hasMntID = id, true
			}
		case "ino":
			if n, err := strconv.ParseUint(val, 10, 64); err == nil {
				ino, hasIno = n, true
			}
		}
	}
	return mntID, hasMntID, ino, hasIno
}

func isRemoteOrFuseFS(fstype string) bool {
	if fstype == "fuse" || strings.HasPrefix(fstype, "fuse.") || fstype == "fuseblk" {
		return true
	}
	switch fstype {
	case "nfs", "nfs4", "cifs", "smb3", "9p":
		return true
	default:
		return false
	}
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
