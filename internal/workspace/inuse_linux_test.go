package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// The main thread runs init, and only it can end as the main thread.
func init() {
	if os.Getenv(userMode) != "leaderless" {
		return
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		os.Stdout.WriteString("ready\n")
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}()
	syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0) // Ends this thread only.
}

// The process has no working directory of its own now, but its threads have.
func TestInUseLeaderless(t *testing.T) {
	dir, _, info := useTree(t)
	only := watch(t)
	pid, end := useStart(t, "leaderless", filepath.Join(dir, "sub"), "")
	only(pid)
	if _, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd"); err == nil {
		t.Fatal("the main thread did not end")
	}
	if count, err := inUse(context.Background(), dir, info); count != 1 || err != nil {
		t.Fatalf("used: %d, %v", count, err)
	}
	end()
	wantFree(t, dir, info)
}

// The set of files is older than the look at the processes.
func TestInUseMadeLater(t *testing.T) {
	for _, mode := range []string{"wait", "map", "directory"} {
		t.Run(mode, func(t *testing.T) {
			dir, _, info := useTree(t)
			watch(t)
			var end func()
			processes = func() ([]int, error) {
				later := filepath.Join(dir, "later")
				var pid int
				if mode == "directory" {
					if err := os.Mkdir(later, 0o700); err != nil {
						t.Fatal(err)
					}
					pid, end = useStart(t, "wait", later, "")
				} else {
					if err := os.WriteFile(later, []byte("late\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					pid, end = useStart(t, mode, "/", later)
				}
				return []int{pid, os.Getpid()}, nil
			}
			if count, err := inUse(context.Background(), dir, info); count != 1 || err != nil {
				t.Fatalf("used: %d, %v", count, err)
			}
			end()
		})
	}
}

// The list of the system, without a limit to the helpers of the test.
func TestInUseWholeSystem(t *testing.T) {
	dir, _, info := useTree(t)
	wantFree(t, dir, info)
}

// A process of which an entry cannot be read for another reason than its owner.
func TestInUseDamaged(t *testing.T) {
	dir, _, info := useTree(t)
	only := watch(t)
	root := procRoot
	t.Cleanup(func() { procRoot = root })
	procRoot = t.TempDir()
	if err := os.MkdirAll(filepath.Join(procRoot, "5"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Not a link.
	if err := os.WriteFile(filepath.Join(procRoot, "5", "cwd"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	only(5)
	if count, err := inUse(context.Background(), dir, info); count != 0 || !errors.Is(err, errUseUnknown) {
		t.Fatalf("got %d, %v", count, err)
	}
	// It can be read, or is gone, a moment later.
	entry := filepath.Join(procRoot, "5", "cwd")
	timer := time.AfterFunc(30*time.Millisecond, func() { os.Remove(entry) })
	defer timer.Stop()
	wantFree(t, dir, info)
	// A refusal for an entry of this user stays unknown.
	if err := os.WriteFile(filepath.Join(procRoot, "5", "cwd"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(procRoot, "5", "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if harmless(filepath.Join(procRoot, "5"), fs.ErrPermission) {
		t.Fatal("own process is harmless")
	}
}

// hide makes this process unreadable for its own user, like a setuid program.
func hide() bool {
	const setDumpable = 4
	_, _, err := syscall.RawSyscall(syscall.SYS_PRCTL, setDumpable, 0, 0)
	return err == 0
}

// watch limits the look to this process and the given ones after a call of the
// returned function, so that other programs of the host do not count.
func watch(t *testing.T) func(...int) {
	system := processes
	t.Cleanup(func() { processes = system })
	return func(pids ...int) {
		processes = func() ([]int, error) { return append(pids, os.Getpid()), nil }
	}
}

// A deleted file is found by its path, which /proc gives without links.
func TestInUseDeleted(t *testing.T) {
	for _, mode := range []string{"wait", "map"} {
		t.Run(mode, func(t *testing.T) {
			dir, _, info := useTree(t)
			only := watch(t)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(filepath.Dir(dir), link); err != nil {
				t.Fatal(err)
			}
			note := filepath.Join(dir, "sub", "note")
			dir = filepath.Join(link, filepath.Base(dir))
			pid, end := useStart(t, mode, "/", note)
			only(pid)
			if err := os.Remove(note); err != nil {
				t.Fatal(err)
			}
			if count, err := inUse(context.Background(), dir, info); count != 1 || err != nil {
				t.Fatalf("used: %d, %v", count, err)
			}
			end()
			wantFree(t, dir, info)
		})
	}
}

func TestInUseProcessList(t *testing.T) {
	dir, _, info := useTree(t)
	only := watch(t)
	only(1 << 30) // Ended since the list was made.
	wantFree(t, dir, info)
	for _, list := range []func() ([]int, error){
		func() ([]int, error) { return nil, nil }, // No /proc.
		func() ([]int, error) { return []int{os.Getpid()}, errors.New("synthetic") },
	} {
		processes = list
		if _, err := inUse(context.Background(), dir, info); !errors.Is(err, errUseUnknown) {
			t.Fatalf("got %v", err)
		}
	}
}

func TestInUseUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every process")
	}
	dir, _, info := useTree(t)
	only := watch(t)
	only(1) // Of another user.
	wantFree(t, dir, info)
	zombie := exec.Command("true")
	if err := zombie.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { zombie.Wait() })
	time.Sleep(100 * time.Millisecond) // Ended, and not yet waited for.
	only(zombie.Process.Pid)
	wantFree(t, dir, info)
	// Not dumpable, such as ssh-agent: a limit, also with the workspace in use.
	pid, end := useStart(t, "hidden", filepath.Join(dir, "sub"), "")
	only(pid)
	wantFree(t, dir, info)
	end()
	// A part of the workspace that cannot be listed can hold a used file.
	closed := filepath.Join(dir, "sub")
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(closed, 0o700) })
	only()
	if _, err := inUse(context.Background(), dir, info); !errors.Is(err, errUseUnknown) {
		t.Fatalf("closed directory: %v", err)
	}
}

type fakeDirEntry string

func (e fakeDirEntry) Name() string               { return string(e) }
func (e fakeDirEntry) IsDir() bool                { return false }
func (e fakeDirEntry) Type() fs.FileMode          { return 0 }
func (e fakeDirEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrNotExist }

func stubProcSeams(t *testing.T) string {
	t.Helper()
	oldRoot, oldReadDir, oldReadLink := procRoot, readDir, readLink
	oldReadFile, oldStatLink, oldSelfMount := readFile, statLink, selfMount
	t.Cleanup(func() {
		procRoot, readDir, readLink = oldRoot, oldReadDir, oldReadLink
		readFile, statLink, selfMount = oldReadFile, oldStatLink, oldSelfMount
	})
	root := t.TempDir()
	procRoot = root
	return root
}

func unpackDev(dev uint64) (major, minor uint64) {
	return (dev >> 8) & 0xfff, (dev & 0xff) | ((dev >> 12) &^ 0xff)
}

func TestInUseFDStatErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		fstype  string
		wantErr bool
	}{
		{"EACCES fuse.sshfs", fs.ErrPermission, "fuse.sshfs", false},
		{"ESTALE nfs4", syscall.ESTALE, "nfs4", false},
		{"EIO fuse.sshfs", syscall.EIO, "fuse.sshfs", false},
		{"ENOTCONN nfs4", syscall.ENOTCONN, "nfs4", false},
		{"EINVAL fuse.sshfs", syscall.EINVAL, "fuse.sshfs", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, info := useTree(t)
			wsID, ok := idOf(info)
			if !ok {
				t.Fatal("missing Stat_t")
			}
			otherMinor := uint64(999)
			if packDev(0, otherMinor) == wsID.dev {
				otherMinor = 998
			}
			only := watch(t)
			root := stubProcSeams(t)
			proc := filepath.Join(root, "5")
			fd9 := filepath.Join(proc, "fd", "9")
			readDir = func(name string) ([]fs.DirEntry, error) {
				if name == filepath.Join(proc, "fd") {
					return []fs.DirEntry{fakeDirEntry("9")}, nil
				}
				return nil, fs.ErrNotExist
			}
			readLink = func(name string) (string, error) {
				if name == fd9 {
					return "/unrelated/mount/file", nil
				}
				return "/unrelated/other", nil
			}
			selfMount = func(string) (uint64, string, bool) { return wsID.dev, "ext4", true }
			readFile = func(name string) ([]byte, error) {
				switch name {
				case filepath.Join(proc, "mountinfo"):
					return fmt.Appendf(nil, "42 1 0:%d / /mnt/remote rw - %s remote rw\n", otherMinor, tc.fstype), nil
				case filepath.Join(proc, "fdinfo", "9"):
					return []byte("pos:\t0\nflags:\t0100000\nmnt_id:\t42\n"), nil
				default:
					return nil, fs.ErrNotExist
				}
			}
			other := filepath.Join(t.TempDir(), "other")
			if err := os.WriteFile(other, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			otherInfo, err := os.Stat(other)
			if err != nil {
				t.Fatal(err)
			}
			statLink = func(name string) (fs.FileInfo, error) {
				if name == fd9 {
					return nil, &fs.PathError{Op: "stat", Path: name, Err: tc.err}
				}
				return otherInfo, nil
			}
			only(5)
			count, err := inUse(context.Background(), dir, info)
			if tc.wantErr {
				if count != 0 || !errors.Is(err, errUseUnknown) {
					t.Fatalf("got %d, %v, want errUseUnknown", count, err)
				}
				return
			}
			if count != 0 || err != nil {
				t.Fatalf("got %d, %v, want 0, nil", count, err)
			}
		})
	}
}

func TestInUseFDStatMountChecks(t *testing.T) {
	dir, _, info := useTree(t)
	wsID, ok := idOf(info)
	if !ok {
		t.Fatal("missing Stat_t")
	}
	noteInfo, err := os.Stat(filepath.Join(dir, "sub", "note"))
	if err != nil {
		t.Fatal(err)
	}
	noteID, ok := idOf(noteInfo)
	if !ok {
		t.Fatal("missing note Stat_t")
	}
	wsMajor, wsMinor := unpackDev(wsID.dev)
	if packDev(wsMajor, wsMinor) != wsID.dev {
		t.Fatalf("unpackDev round-trip failed for %#x", wsID.dev)
	}
	otherMinor := uint64(999)
	if packDev(0, otherMinor) == wsID.dev {
		otherMinor = 998
	}
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	otherInfo, err := os.Stat(other)
	if err != nil {
		t.Fatal(err)
	}

	wsMountLine := fmt.Sprintf("10 1 %d:%d / /ws rw - ext4 /dev/sda1 rw\n", wsMajor, wsMinor)
	noteMajor, noteMinor := unpackDev(noteID.dev)
	noteMountLine := fmt.Sprintf("10 1 %d:%d / /ws rw - ext4 /dev/sda1 rw\n", noteMajor, noteMinor)
	diffExt4Line := fmt.Sprintf("42 1 0:%d / /lower rw - ext4 /dev/sdb1 rw\n", otherMinor)
	diffFuseLine := fmt.Sprintf("42 1 0:%d / /remote rw - fuse.sshfs remote rw\n", otherMinor)

	for _, tc := range []struct {
		name      string
		err       error
		wsFS      string
		wsKnown   bool
		mountInfo []byte
		mountErr  error
		fdInfo    []byte
		fdErr     error
		wantCount int
		wantErr   bool
	}{
		{"same dev EACCES", fs.ErrPermission, "ext4", true, []byte(wsMountLine), nil, []byte("mnt_id:\t10\n"), nil, 0, true},
		{"same dev ESTALE", syscall.ESTALE, "ext4", true, []byte(wsMountLine), nil, []byte("mnt_id:\t10\n"), nil, 0, true},
		{"same dev matching ino", fs.ErrPermission, "ext4", true, []byte(noteMountLine), nil, fmt.Appendf(nil, "mnt_id:\t10\nino:\t%d\n", noteID.ino), nil, 1, false},
		{"fdinfo unreadable", fs.ErrPermission, "ext4", true, []byte(diffFuseLine), nil, nil, fs.ErrPermission, 0, true},
		{"mountinfo unreadable", fs.ErrPermission, "ext4", true, nil, fs.ErrPermission, []byte("mnt_id:\t42\n"), nil, 0, true},
		{"missing mnt_id", fs.ErrPermission, "ext4", true, []byte(diffFuseLine), nil, []byte("pos:\t0\n"), nil, 0, true},
		{"unmatched mnt_id", fs.ErrPermission, "ext4", true, []byte(diffFuseLine), nil, []byte("mnt_id:\t99\n"), nil, 0, true},
		{"workspace mount unknown", fs.ErrPermission, "", false, []byte(diffFuseLine), nil, []byte("mnt_id:\t42\n"), nil, 0, true},
		{"overlay with ext4 other dev", fs.ErrPermission, "overlay", true, []byte(diffExt4Line), nil, []byte("mnt_id:\t42\n"), nil, 0, true},
		{"overlay with fuse.sshfs other dev", fs.ErrPermission, "overlay", true, []byte(diffFuseLine), nil, []byte("mnt_id:\t42\n"), nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			only := watch(t)
			root := stubProcSeams(t)
			proc := filepath.Join(root, "5")
			fd9 := filepath.Join(proc, "fd", "9")
			readDir = func(name string) ([]fs.DirEntry, error) {
				if name == filepath.Join(proc, "fd") {
					return []fs.DirEntry{fakeDirEntry("9")}, nil
				}
				return nil, fs.ErrNotExist
			}
			readLink = func(name string) (string, error) {
				if name == fd9 {
					return "/unrelated/path", nil
				}
				return "/unrelated/other", nil
			}
			selfMount = func(string) (uint64, string, bool) { return wsID.dev, tc.wsFS, tc.wsKnown }
			readFile = func(name string) ([]byte, error) {
				switch name {
				case filepath.Join(proc, "mountinfo"):
					return tc.mountInfo, tc.mountErr
				case filepath.Join(proc, "fdinfo", "9"):
					return tc.fdInfo, tc.fdErr
				default:
					return nil, fs.ErrNotExist
				}
			}
			statLink = func(name string) (fs.FileInfo, error) {
				if name == fd9 {
					return nil, &fs.PathError{Op: "stat", Path: name, Err: tc.err}
				}
				return otherInfo, nil
			}
			only(5)
			count, err := inUse(context.Background(), dir, info)
			if tc.wantErr {
				if count != 0 || !errors.Is(err, errUseUnknown) {
					t.Fatalf("got %d, %v, want errUseUnknown", count, err)
				}
				return
			}
			if count != tc.wantCount || err != nil {
				t.Fatalf("got %d, %v, want %d, nil", count, err, tc.wantCount)
			}
		})
	}
}

func TestInUseWorkspaceMountSelf(t *testing.T) {
	dir, _, _ := useTree(t)
	_, fstype, ok := workspaceMount(dir)
	if !ok || fstype == "" {
		t.Fatalf("workspaceMount(%q) = ok:%v fstype:%q", dir, ok, fstype)
	}
}

func TestInUseFDTargetMatchesBeforeStat(t *testing.T) {
	dir, _, info := useTree(t)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	otherInfo, err := os.Stat(other)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		target string
		err    error
	}{
		{"root EACCES", resolved, fs.ErrPermission},
		{"below ESTALE", filepath.Join(resolved, "sub", "note"), syscall.ESTALE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			only := watch(t)
			root := stubProcSeams(t)
			proc := filepath.Join(root, "5")
			fd9 := filepath.Join(proc, "fd", "9")
			readDir = func(name string) ([]fs.DirEntry, error) {
				if name == filepath.Join(proc, "fd") {
					return []fs.DirEntry{fakeDirEntry("9")}, nil
				}
				return nil, fs.ErrNotExist
			}
			readLink = func(name string) (string, error) {
				if name == fd9 {
					return tc.target, nil
				}
				return "/unrelated/other", nil
			}
			statLink = func(name string) (fs.FileInfo, error) {
				if name == fd9 {
					return nil, &fs.PathError{Op: "stat", Path: name, Err: tc.err}
				}
				return otherInfo, nil
			}
			only(5)
			if count, err := inUse(context.Background(), dir, info); count != 1 || err != nil {
				t.Fatalf("got %d, %v, want 1, nil", count, err)
			}
		})
	}
}

func TestInUseTaskEnumOnlyWhenGone(t *testing.T) {
	dir, _, info := useTree(t)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("EACCES skips task", func(t *testing.T) {
		only := watch(t)
		root := stubProcSeams(t)
		proc := filepath.Join(root, "5")
		taskCalled := false
		readDir = func(name string) ([]fs.DirEntry, error) {
			if name == filepath.Join(proc, "task") {
				taskCalled = true
				return nil, fs.ErrPermission
			}
			return nil, fs.ErrPermission
		}
		readLink = func(string) (string, error) { return "", fs.ErrPermission }
		only(5)
		if count, err := inUse(context.Background(), dir, info); count != 0 || err != nil {
			t.Fatalf("got %d, %v, want 0, nil", count, err)
		}
		if taskCalled {
			t.Fatal("enumerated /task on EACCES")
		}
	})
	t.Run("ENOENT enumerates task", func(t *testing.T) {
		only := watch(t)
		root := stubProcSeams(t)
		proc := filepath.Join(root, "5")
		taskCalled := false
		readDir = func(name string) ([]fs.DirEntry, error) {
			if name == filepath.Join(proc, "task") {
				taskCalled = true
				return []fs.DirEntry{fakeDirEntry("6")}, nil
			}
			return nil, fs.ErrNotExist
		}
		readLink = func(name string) (string, error) {
			if name == filepath.Join(proc, "task", "6", "cwd") {
				return resolved, nil
			}
			return "", fs.ErrNotExist
		}
		only(5)
		if count, err := inUse(context.Background(), dir, info); count != 1 || err != nil {
			t.Fatalf("got %d, %v, want 1, nil", count, err)
		}
		if !taskCalled {
			t.Fatal("did not enumerate /task on ENOENT")
		}
	})
}

func TestInUseNonFDStatFailsClosed(t *testing.T) {
	dir, _, info := useTree(t)
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	otherInfo, err := os.Stat(other)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		link string
		err  error
	}{
		{"cwd EIO", "cwd", syscall.EIO},
		{"exe ESTALE", "exe", syscall.ESTALE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			only := watch(t)
			root := stubProcSeams(t)
			proc := filepath.Join(root, "5")
			target := filepath.Join(proc, tc.link)
			readDir = func(string) ([]fs.DirEntry, error) { return nil, fs.ErrNotExist }
			readLink = func(string) (string, error) { return "/unrelated/other", nil }
			statLink = func(name string) (fs.FileInfo, error) {
				if name == target {
					return nil, &fs.PathError{Op: "stat", Path: name, Err: tc.err}
				}
				return otherInfo, nil
			}
			only(5)
			if count, err := inUse(context.Background(), dir, info); count != 0 || !errors.Is(err, errUseUnknown) {
				t.Fatalf("got %d, %v, want errUseUnknown", count, err)
			}
		})
	}
}
