//go:build linux || darwin

package workspace

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const userMode = "PR_GUARD_TEST_USER"

// TestUserProcess is the program that uses a file. It runs until its input ends.
func TestUserProcess(t *testing.T) {
	mode, path := os.Getenv(userMode), os.Getenv(userMode+"_PATH")
	if mode == "" {
		t.Skip("a helper process")
	}
	var file *os.File
	var err error
	if path != "" {
		if file, err = os.Open(path); err != nil {
			os.Exit(1)
		}
	}
	switch mode {
	case "map": // Only the mapping is left.
		if _, err := syscall.Mmap(int(file.Fd()), 0, 1, syscall.PROT_READ, syscall.MAP_SHARED); err != nil {
			os.Exit(1)
		}
		file.Close()
	case "hidden":
		if !hide() {
			os.Exit(1)
		}
	}
	os.Stdout.WriteString("ready\n")
	io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// useStart starts the helper in dir and returns its ID and how to end it.
func useStart(t *testing.T, mode, dir, path string) (int, func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestUserProcess$")
	cmd.Env = append(os.Environ(), userMode+"="+mode, userMode+"_PATH="+path)
	cmd.Dir = dir
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := false
	end := func() {
		if !done {
			done = true
			input.Close()
			cmd.Wait()
		}
	}
	t.Cleanup(end)
	if line, err := bufio.NewReader(output).ReadString('\n'); line != "ready\n" {
		t.Fatalf("helper: %q, %v", line, err)
	}
	return cmd.Process.Pid, end
}

// useTree makes a workspace with one file, and a sibling whose name begins with
// the name of the workspace.
func useTree(t *testing.T) (dir, sibling string, info fs.FileInfo) {
	t.Helper()
	root := t.TempDir()
	dir, sibling = filepath.Join(root, "work"), filepath.Join(root, "work-other")
	for _, d := range []string{filepath.Join(dir, "sub"), sibling} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{filepath.Join(dir, "sub"), sibling} {
		if err := os.WriteFile(filepath.Join(d, "note"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, sibling, info
}

// wantFree tries a few times: an indexer of the system can read a new file.
func wantFree(t *testing.T, dir string, info fs.FileInfo) {
	t.Helper()
	for try := 0; ; try++ {
		count, err := inUse(context.Background(), dir, info)
		if count == 0 && err == nil {
			return
		}
		if try == 20 {
			t.Fatalf("not free: %d, %v", count, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestInUse(t *testing.T) {
	for name, use := range map[string]func(t *testing.T, dir string) (string, string, string){
		"working directory": func(_ *testing.T, dir string) (string, string, string) {
			return "wait", filepath.Join(dir, "sub"), ""
		},
		"open file": func(_ *testing.T, dir string) (string, string, string) {
			return "wait", "/", filepath.Join(dir, "sub", "note")
		},
		"mapped file": func(_ *testing.T, dir string) (string, string, string) {
			return "map", "/", filepath.Join(dir, "sub", "note")
		},
		"through a link": func(t *testing.T, dir string) (string, string, string) {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(dir, link); err != nil {
				t.Fatal(err)
			}
			return "wait", link, ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _, info := useTree(t)
			only := watch(t)
			mode, work, file := use(t, dir)
			pid, end := useStart(t, mode, work, file)
			// The list of the system. It can also be unknown, but never free.
			if count, err := inUse(context.Background(), dir, info); count != 1 {
				t.Fatalf("used: %d, %v", count, err)
			}
			only(pid)
			var by []int
			ctx := withHooks(context.Background(), hooks{inUseBy: func(pid int) { by = append(by, pid) }})
			if count, err := inUse(ctx, dir, info); count != 1 || err != nil || !slices.Equal(by, []int{pid}) {
				t.Fatalf("used: %d by %v, want %d, %v", count, by, pid, err)
			}
			end()
			wantFree(t, dir, info)
		})
	}
}

func TestInUseSibling(t *testing.T) {
	dir, sibling, info := useTree(t)
	only := watch(t)
	pid, _ := useStart(t, "wait", sibling, filepath.Join(sibling, "note"))
	only(pid)
	wantFree(t, dir, info)
}

func TestInUseOwnProcess(t *testing.T) {
	dir, _, info := useTree(t)
	watch(t)(os.Getpid())
	file, err := os.Open(filepath.Join(dir, "sub", "note"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	wantFree(t, dir, info)
}

func TestInUseUnknown(t *testing.T) {
	dir, sibling, info := useTree(t)
	watch(t)()
	unknown := func(ctx context.Context, path string) {
		t.Helper()
		if _, err := inUse(ctx, path, info); !errors.Is(err, errUseUnknown) {
			t.Fatalf("got %v", err)
		}
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	unknown(ended, dir)
	unknown(context.Background(), sibling) // Another directory than the proven one.
	unknown(context.Background(), dir+"-gone")

	entries, limit := useEntries, useLimit
	t.Cleanup(func() { useEntries, useLimit = entries, limit })
	useEntries = 2
	unknown(context.Background(), dir)
	useEntries, useLimit = entries, 0
	unknown(context.Background(), dir)
}

func TestLsofPrograms(t *testing.T) {
	self := "p" + strconv.Itoa(os.Getpid()) + "\nfcwd\nD0x10\ni7\n"
	for name, c := range map[string]struct {
		output string
		count  int
		known  bool
	}{
		"own only":            {self, 0, true},
		"one program, twice":  {self + "p5\nfcwd\nD0x10\ni7\nftxt\nD0x10\ni7\n", 1, true},
		"two programs":        {self + "p5\nf3\nD0x10\ni7\np6\nf3\ni7\nD0x10\n", 2, true},
		"other device":        {self + "p5\nf3\nD0x11\ni7\n", 0, true},
		"fields of two files": {self + "p5\nf3\nD0x10\nf4\ni7\n", 0, true},
		"fields of two pids":  {self + "p5\nf3\nD0x10\np6\ni7\n", 0, true},
		"skipped process":     {self + "p9\nfcwd\nD0x10\ni7\n", 0, true},
		"made after the walk": {self + "p5\nf3\nD0x10\ni8\nn/w/new\n", 1, true},
		"escaped name":        {self + "p5\nfcwd\nn/\\x77/\"a\"\n", 1, true},
		"sibling by name":     {self + "p5\nf3\nD0x10\ni8\nn/w-other/new\n", 0, true},
		"own new file":        {self + "f3\nn/w/new\n", 0, true},
		"not a file":          {self + "p5\nf3\nD0x10\niTCP\n", 0, true},
		"without this one":    {"p5\nfcwd\nD0x10\ni8\n", 0, false},
		"empty":               {"", 0, false},
		"damaged":             {self + "pnone\n", 0, false},
	} {
		l := &look{ctx: context.Background(), files: map[fileID]bool{{0x10, 7}: true}, path: "/w", left: 100}
		count, err := l.lsofPrograms([]byte(c.output), 9)
		if count != c.count || (err == nil) != c.known {
			t.Errorf("%s: %d, %v", name, count, err)
		}
	}
}

func TestCapped(t *testing.T) {
	output := &capped{left: 4}
	for range 2 {
		if _, err := io.Copy(output, strings.NewReader("abc")); err != nil {
			t.Fatal(err)
		}
	}
	if output.left >= 0 || output.kept.String() != "abc" {
		t.Fatalf("%d, %q", output.left, output.kept.String())
	}
}
