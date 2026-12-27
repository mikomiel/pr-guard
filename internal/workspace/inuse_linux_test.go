package workspace

import (
	"context"
	"errors"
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
