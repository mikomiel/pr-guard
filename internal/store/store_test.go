//go:build linux || darwin

package store

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type value struct {
	Text string `json:"text"`
}

// TestMain also runs this binary as the other processes of the tests.
func TestMain(m *testing.M) {
	role, path := os.Getenv("STORE_ROLE"), os.Getenv("STORE_PATH")
	if role == "" {
		os.Exit(m.Run())
	}
	if role == "child" {
		io.Copy(io.Discard, os.Stdin) // Ends when the test closes the pipe.
		os.Exit(0)
	}
	d, err := Open(path, "things")
	if err != nil {
		panic(err)
	}
	l, err := d.Lock("one")
	if err != nil {
		panic(err)
	}
	switch role {
	case "writer": // Replaces the record until it is killed.
		for i := 0; ; i++ {
			if err := l.Write(1, value{strings.Repeat([]string{"a", "b"}[i%2], 1<<18)}); err != nil {
				panic(err)
			}
			if i == 1 {
				fmt.Println("ready")
			}
		}
	case "parent", "parent-without": // Holds the lock and has a child.
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "STORE_ROLE=child")
		child.Stdin = os.Stdin
		if role == "parent" {
			child.ExtraFiles = []*os.File{l.File()}
		}
		if err := child.Start(); err != nil {
			panic(err)
		}
	}
	fmt.Println("ready")
	io.Copy(io.Discard, os.Stdin)
	l.Close()
	os.Exit(0)
}

// start runs this binary in a role and waits until it is ready. Closing the
// returned pipe ends the process and its child.
func start(t *testing.T, role, path string) (*exec.Cmd, io.Closer) {
	t.Helper()
	in, stdin, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "STORE_ROLE="+role, "STORE_PATH="+path)
	cmd.Stdin, cmd.Stderr = in, os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	in.Close()
	t.Cleanup(func() { stdin.Close(); cmd.Process.Kill(); cmd.Wait() })
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Fatal(line, err)
	}
	return cmd, stdin
}

func kill(cmd *exec.Cmd) {
	cmd.Process.Kill()
	cmd.Wait()
}

func open(t *testing.T, path string) *Dir {
	t.Helper()
	d, err := Open(path, "things")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func lock(t *testing.T, d *Dir, name string) *Lock {
	t.Helper()
	l, err := d.Lock(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func TestKillDuringWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	d := open(t, path)
	whole := func() {
		t.Helper()
		var got value
		err := d.Read("one", 1, &got)
		if err != nil || len(got.Text) != 1<<18 || strings.Trim(got.Text, got.Text[:1]) != "" {
			t.Fatal(len(got.Text), err)
		}
	}
	for range 10 {
		writer, _ := start(t, "writer", path) // Starts over what the last one left.
		for range 20 {
			whole() // While the writer runs.
		}
		kill(writer)
		whole()
	}
	// A leftover of a killed writer changes nothing.
	temp := filepath.Join(path, "things", "one.tmp")
	if err := os.WriteFile(temp, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	whole()
	if err := lock(t, d, "one").Write(1, value{"new"}); err != nil {
		t.Fatal(err)
	}
	var got value
	if err := d.Read("one", 1, &got); err != nil || got.Text != "new" {
		t.Fatal(got, err)
	}
	if names, err := d.Names(); err != nil || !slices.Equal(names, []string{"one"}) {
		t.Fatal(names, err)
	}
}

func TestLockOfKilledProcess(t *testing.T) {
	for role, inherited := range map[string]bool{"holder": false, "parent-without": false, "parent": true} {
		t.Run(role, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state")
			d := open(t, path)
			holder, stdin := start(t, role, path)
			if _, err := d.Lock("one"); !errors.Is(err, ErrBusy) {
				t.Fatal(err)
			}
			lock(t, d, "two") // Another name is free.
			kill(holder)
			l, err := d.Lock("one")
			if !inherited {
				if err != nil {
					t.Fatal(err)
				}
				l.Close()
				return
			}
			if !errors.Is(err, ErrBusy) {
				t.Fatal("the child lost the lock:", err)
			}
			stdin.Close() // The child ends.
			for end := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
				if l, err := d.Lock("one"); err == nil {
					l.Close()
					return
				} else if time.Now().After(end) {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestLockInOneProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	d := open(t, path)
	first := lock(t, d, "one")
	if _, err := d.Lock("one"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	// A replaced lock file gives its old holder no right to write.
	file := filepath.Join(path, "things", "one.lock")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	second := lock(t, d, "one")
	if first.Write(1, value{}) == nil {
		t.Fatal("wrote with a replaced lock")
	}
	second.Close()
	if second.Write(1, value{}) == nil {
		t.Fatal("wrote with a closed lock")
	}
}

// Calls that make the same lock file at once must all open it. Without the rule
// in openFile, this fails on macOS.
func TestLockMadeAtOnce(t *testing.T) {
	d := open(t, filepath.Join(t.TempDir(), "state"))
	for i := range 100 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				<-start
				switch l, err := d.Lock(fmt.Sprint("name-", i)); {
				case err == nil:
					l.Close()
				case !errors.Is(err, ErrBusy):
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
	}
}

func TestLockFileReplacedBeforeLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	d := open(t, path)
	t.Cleanup(func() { lockFile = flock })
	lockFile = func(f *os.File) error {
		file := filepath.Join(path, "things", "one.lock")
		if err := errors.Join(os.Remove(file), os.WriteFile(file, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		return flock(f)
	}
	if _, err := d.Lock("one"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
}

// The process that created a directory can have died before it synced the entry.
func TestOpenSyncsOldEntries(t *testing.T) {
	recordSynced := func(state string, synced *[]string) func(*os.File) error {
		return func(f *os.File) error {
			info, err := f.Stat()
			if err != nil {
				return err
			}
			for _, dir := range []string{filepath.Dir(state), state} {
				if other, err := os.Stat(dir); err == nil && os.SameFile(info, other) {
					*synced = append(*synced, dir)
				}
			}
			return nil
		}
	}

	path := filepath.Join(t.TempDir(), "state")
	open(t, path)
	t.Cleanup(func() { fsync = (*os.File).Sync })
	var synced []string
	fsync = recordSynced(path, &synced)
	open(t, path)
	if !slices.Equal(synced, []string{filepath.Dir(path), path}) {
		t.Fatalf("reopen: %v", synced)
	}
	fsync = func(*os.File) error { return errIO }
	if _, err := Open(path, "things"); !errors.Is(err, errIO) {
		t.Fatalf("failing fsync: %v", err)
	}

	// Retry after a failed parent sync at the state_dir level must resync both.
	fresh := filepath.Join(t.TempDir(), "state")
	fsync = func(*os.File) error { return errIO }
	if _, err := Open(fresh, "things"); !errors.Is(err, errIO) {
		t.Fatalf("fresh state failed sync: %v", err)
	}
	if info, err := os.Stat(fresh); err != nil || !info.IsDir() {
		t.Fatalf("expected unsynced state dir %s to exist: %v, %v", fresh, info, err)
	}
	synced = nil
	fsync = recordSynced(fresh, &synced)
	d, err := Open(fresh, "things")
	if err != nil {
		t.Fatalf("retry fresh state: %v", err)
	}
	d.Close()
	if !slices.Equal(synced, []string{filepath.Dir(fresh), fresh}) {
		t.Fatalf("retry fresh state synced=%v", synced)
	}

	// Retry after a failed parent sync at the kind subdir level must resync state.
	stateInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fsync = func(f *os.File) error {
		if info, err := f.Stat(); err == nil && os.SameFile(info, stateInfo) {
			return errIO
		}
		return f.Sync()
	}
	if _, err := Open(path, "archives"); !errors.Is(err, errIO) {
		t.Fatalf("archives failed sync: %v", err)
	}
	if info, err := os.Stat(filepath.Join(path, "archives")); err != nil || !info.IsDir() {
		t.Fatalf("expected unsynced archives dir to exist: %v, %v", info, err)
	}
	synced = nil
	fsync = recordSynced(path, &synced)
	d, err = Open(path, "archives")
	if err != nil {
		t.Fatalf("retry archives: %v", err)
	}
	d.Close()
	if !slices.Equal(synced, []string{filepath.Dir(path), path}) {
		t.Fatalf("retry archives synced=%v", synced)
	}
}

func TestOpenExisting(t *testing.T) {
	base := t.TempDir()
	missingState := filepath.Join(base, "missing")
	if d, err := OpenExisting(missingState, "things"); !errors.Is(err, fs.ErrNotExist) || d != nil {
		t.Fatalf("missing state: %v, %v", d, err)
	}
	if _, err := os.Lstat(missingState); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing state was created: %v", err)
	}

	state := filepath.Join(base, "state")
	w := open(t, state)
	l := lock(t, w, "one")
	if err := l.Write(1, value{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	l.Close()
	w.Close()

	missingKind := filepath.Join(state, "other")
	if d, err := OpenExisting(state, "other"); !errors.Is(err, fs.ErrNotExist) || d != nil {
		t.Fatalf("missing kind: %v, %v", d, err)
	}
	if _, err := os.Lstat(missingKind); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing kind was created: %v", err)
	}

	t.Cleanup(func() { fsync = (*os.File).Sync })
	fsync = func(*os.File) error {
		t.Fatal("OpenExisting must not call fsync")
		return nil
	}
	d, err := OpenExisting(state, "things")
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	var got value
	if err := d.Read("one", 1, &got); err != nil || got.Text != "hello" {
		d.Close()
		t.Fatalf("Read: got=%+v err=%v", got, err)
	}
	d.Close()

	for _, badKind := range []string{"", "../x"} {
		if _, err := OpenExisting(state, badKind); !errors.Is(err, errPath) {
			t.Errorf("kind %q: %v", badKind, err)
		}
	}
	for _, badPath := range []string{"", "relative", state + "/"} {
		if _, err := OpenExisting(badPath, "things"); !errors.Is(err, errPath) {
			t.Errorf("path %q: %v", badPath, err)
		}
	}

	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	badMakers := map[string]func(string) error{
		"symlink":        func(p string) error { return os.Symlink(target, p) },
		"file":           func(p string) error { return os.WriteFile(p, nil, 0o600) },
		"group-writable": func(p string) error { return errors.Join(os.Mkdir(p, 0o700), os.Chmod(p, 0o770)) },
		"world-writable": func(p string) error { return errors.Join(os.Mkdir(p, 0o700), os.Chmod(p, 0o702)) },
	}
	for name, makeBad := range badMakers {
		badState := filepath.Join(base, "badstate-"+name)
		if err := makeBad(badState); err != nil {
			t.Fatal(name, err)
		}
		if _, err := OpenExisting(badState, "things"); !errors.Is(err, errUnsafe) {
			t.Errorf("state %s: %v", name, err)
		}
		badKind := filepath.Join(state, "bad"+strings.ReplaceAll(name, "-", ""))
		if err := makeBad(badKind); err != nil {
			t.Fatal(name, err)
		}
		if _, err := OpenExisting(state, filepath.Base(badKind)); !errors.Is(err, errUnsafe) {
			t.Errorf("kind %s: %v", name, err)
		}
	}
}

func TestOpenWithTraverseOnlyParent(t *testing.T) {
	seedState := func(t *testing.T, state string) {
		t.Helper()
		d := open(t, state)
		l := lock(t, d, "one")
		if err := l.Write(1, value{Text: "things"}); err != nil {
			t.Fatal(err)
		}
		l.Close()
		d.Close()
	}

	verifyReadOnly := func(t *testing.T, state string) {
		t.Helper()
		t.Cleanup(func() { fsync = (*os.File).Sync })
		fsync = func(*os.File) error {
			t.Error("read-only open must not call fsync")
			return errIO
		}
		root, err := OpenExistingRoot(state)
		if err != nil {
			t.Fatalf("OpenExistingRoot: %v", err)
		}
		root.Close()
		d, err := OpenExisting(state, "things")
		if err != nil {
			t.Fatalf("OpenExisting: %v", err)
		}
		var got value
		if err := d.Read("one", 1, &got); err != nil || got.Text != "things" {
			d.Close()
			t.Fatalf("OpenExisting Read: got=%+v err=%v", got, err)
		}
		d.Close()
	}

	verifyWritable := func(t *testing.T, state, parent string, checkNoParentSync bool) {
		t.Helper()
		t.Cleanup(func() { fsync = (*os.File).Sync })
		parentInfo, err := os.Stat(parent)
		if err != nil {
			t.Fatal(err)
		}
		stateInfo, err := os.Stat(state)
		if err != nil {
			t.Fatal(err)
		}
		var stateSynced bool
		fsync = func(f *os.File) error {
			if info, err := f.Stat(); err == nil {
				if checkNoParentSync && os.SameFile(info, parentInfo) {
					t.Error("must not fsync traverse-only parent")
				}
				if os.SameFile(info, stateInfo) {
					stateSynced = true
				}
			}
			return f.Sync()
		}
		root, err := OpenRoot(state)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		root.Close()
		for _, kind := range []string{"things", "other"} {
			d, err := Open(state, kind)
			if err != nil {
				t.Fatalf("Open(%s): %v", kind, err)
			}
			l, err := d.Lock("one")
			if err != nil {
				d.Close()
				t.Fatalf("Lock(%s): %v", kind, err)
			}
			if err := l.Write(1, value{Text: kind}); err != nil {
				l.Close()
				d.Close()
				t.Fatalf("Write(%s): %v", kind, err)
			}
			l.Close()
			var got value
			if err := d.Read("one", 1, &got); err != nil || got.Text != kind {
				d.Close()
				t.Fatalf("Read(%s): got=%+v err=%v", kind, got, err)
			}
			d.Close()
		}
		if !stateSynced {
			t.Error("expected writable Open to sync state dir for kind")
		}
	}

	t.Run("real traverse-only parent", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "parent")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		state := filepath.Join(parent, "state")
		seedState(t, state)
		// Mode 0111 denies read/write even to the owning non-root user while
		// allowing traversal, mirroring a root-owned 0711 parent directory.
		if err := os.Chmod(parent, 0o111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(parent, 0o700) })
		verifyReadOnly(t, state)
		verifyWritable(t, state, parent, os.Geteuid() != 0)
	})

	t.Run("permission fallback", func(t *testing.T) {
		parent := t.TempDir()
		state := filepath.Join(parent, "state")
		seedState(t, state)
		t.Cleanup(func() { openParent = os.OpenRoot })
		openParent = func(p string) (*os.Root, error) {
			if p == parent || p == "/" {
				return nil, fs.ErrPermission
			}
			return os.OpenRoot(p)
		}

		verifyReadOnly(t, state)
		verifyWritable(t, state, parent, true)

		missing := filepath.Join(parent, "missing")
		if root, err := OpenExistingRoot(missing); !errors.Is(err, fs.ErrNotExist) || root != nil {
			t.Fatalf("missing OpenExistingRoot: %v, %v", root, err)
		}
		if d, err := OpenExisting(missing, "things"); !errors.Is(err, fs.ErrNotExist) || d != nil {
			t.Fatalf("missing OpenExisting: %v, %v", d, err)
		}
		if root, err := OpenRoot(missing); !errors.Is(err, errIO) || root != nil {
			t.Fatalf("missing OpenRoot: %v, %v", root, err)
		}
		if dir, err := Open(missing, "things"); !errors.Is(err, errIO) || dir != nil {
			t.Fatalf("missing Open: %v, %v", dir, err)
		}
		missingKind := filepath.Join(state, "absent")
		if d, err := OpenExisting(state, "absent"); !errors.Is(err, fs.ErrNotExist) || d != nil {
			t.Fatalf("missing kind OpenExisting: %v, %v", d, err)
		}
		if _, err := os.Lstat(missingKind); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("missing kind was created: %v", err)
		}

		target := filepath.Join(parent, "target")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, makeBad := range map[string]func(string) error{
			"symlink": func(p string) error { return os.Symlink(target, p) },
			"file":    func(p string) error { return os.WriteFile(p, nil, 0o600) },
			"group-writable": func(p string) error {
				return errors.Join(os.Mkdir(p, 0o700), os.Chmod(p, 0o770))
			},
			"world-writable": func(p string) error {
				return errors.Join(os.Mkdir(p, 0o700), os.Chmod(p, 0o702))
			},
		} {
			bad := filepath.Join(parent, "bad-"+name)
			if err := makeBad(bad); err != nil {
				t.Fatal(name, err)
			}
			if _, err := OpenExistingRoot(bad); !errors.Is(err, errUnsafe) {
				t.Errorf("%s OpenExistingRoot: %v", name, err)
			}
			if _, err := OpenExisting(bad, "things"); !errors.Is(err, errUnsafe) {
				t.Errorf("%s OpenExisting: %v", name, err)
			}
			if _, err := OpenRoot(bad); !errors.Is(err, errUnsafe) {
				t.Errorf("%s OpenRoot: %v", name, err)
			}
			if _, err := Open(bad, "things"); !errors.Is(err, errUnsafe) {
				t.Errorf("%s Open: %v", name, err)
			}
		}

		if _, err := OpenExistingRoot("/"); !errors.Is(err, errUnsafe) {
			t.Errorf("root OpenExistingRoot: %v", err)
		}
		if _, err := OpenExisting("/", "things"); !errors.Is(err, errUnsafe) {
			t.Errorf("root OpenExisting: %v", err)
		}
		if _, err := OpenRoot("/"); !errors.Is(err, errUnsafe) {
			t.Errorf("root OpenRoot: %v", err)
		}
	})
}

func TestRefused(t *testing.T) {
	const good = `{"version":1,"data":{"text":"old"}}`
	for name, content := range map[string]string{
		"empty": "", "cut": good[:20], "two": good + good, "no version": `{"data":{}}`,
		"other version": `{"version":2,"data":{}}`, "no data": `{"version":1}`,
		"null": `{"version":1,"data":null}`, "extra": `{"version":1,"data":{},"x":1}`,
		"field": `{"version":1,"data":{"x":1}}`, "case": `{"version":1,"data":{"Text":""}}`,
		"repeated": `{"version":1,"data":{"text":"","text":""}}`,
		"large":    good + strings.Repeat(" ", maxRecord),
	} {
		path := filepath.Join(t.TempDir(), "state")
		d := open(t, path)
		if err := os.WriteFile(filepath.Join(path, "things", "one.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		var got value
		if err := d.Read("one", 1, &got); !errors.Is(err, errRecord) {
			t.Error(name, err)
		}
	}

	path := filepath.Join(t.TempDir(), "state")
	d := open(t, path)
	l := lock(t, d, "one")
	var got value
	if err := d.Read("one", 1, &got); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := l.Write(1, value{strings.Repeat("a", maxRecord)}); !errors.Is(err, errRecord) {
		t.Fatal(err)
	}
	// A record without a version is not version 0.
	record := filepath.Join(path, "things", "one.json")
	if err := l.Write(0, value{}); !errors.Is(err, errRecord) {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(`{"data":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.Read("one", 0, &got); !errors.Is(err, errRecord) {
		t.Fatal(err)
	}
	if err := l.Write(1, value{"old"}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", "things", "things/one.json", "things/one.lock"} {
		info, err := os.Stat(filepath.Join(path, mode))
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Error("others can read", mode, err)
		}
	}
	for _, name := range []string{"", "..", "../one", "a/b", "One", "one.json", strings.Repeat("a", 65)} {
		if _, err := d.Lock(name); !errors.Is(err, errName) {
			t.Error(name, err)
		}
		if err := d.Read(name, 1, &got); !errors.Is(err, errName) {
			t.Error(name, err)
		}
	}

	other := filepath.Join(path, "things", "other")
	for name, change := range map[string]func() error{
		"writable":  func() error { return os.Chmod(record, 0o620) },
		"symlink":   func() error { return errors.Join(os.Rename(record, other), os.Symlink("other", record)) },
		"dangling":  func() error { return errors.Join(os.Remove(record), os.Symlink("other", record)) },
		"hard link": func() error { return os.Link(record, other) },
		"directory": func() error { return errors.Join(os.Remove(record), os.Mkdir(record, 0o700)) },
		"pipe":      func() error { return errors.Join(os.Remove(record), syscall.Mkfifo(record, 0o600)) },
	} {
		os.Remove(record)
		os.Remove(other)
		if err := errors.Join(l.Write(1, value{"old"}), change()); err != nil {
			t.Fatal(name, err)
		}
		if err := d.Read("one", 1, &got); !errors.Is(err, errUnsafe) {
			t.Error(name, "read:", err)
		}
		if err := l.Write(1, value{"new"}); !errors.Is(err, errUnsafe) {
			t.Error(name, "write:", err)
		}
	}
}

func TestRefusedDirectory(t *testing.T) {
	for _, below := range []string{"state", "state/things"} {
		for name, change := range map[string]func(string) error{
			"writable": func(dir string) error { return os.Chmod(dir, 0o702) },
			"link": func(dir string) error {
				return errors.Join(os.Rename(dir, dir+"-real"), os.Symlink(filepath.Base(dir)+"-real", dir))
			},
			"file": func(dir string) error { return errors.Join(os.RemoveAll(dir), os.WriteFile(dir, nil, 0o600)) },
		} {
			base := t.TempDir()
			path := filepath.Join(base, "state")
			open(t, path)
			if err := change(filepath.Join(base, below)); err != nil {
				t.Fatal(err)
			}
			if d, err := Open(path, "things"); !errors.Is(err, errUnsafe) {
				t.Error(below, name, d, err)
			}
		}
	}
	for _, path := range []string{"", "state", t.TempDir() + "/", filepath.Join(t.TempDir(), "no", "state")} {
		if _, err := Open(path, "things"); err == nil {
			t.Error("opened", path)
		}
	}
}

func TestReserveAndRemove(t *testing.T) {
	d := open(t, filepath.Join(t.TempDir(), "state"))
	l, err := d.Reserve("one")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.Write(1, value{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Reserve("one"); !errors.Is(err, ErrTaken) {
		t.Errorf("with a record: %v", err)
	}
	for range 2 {
		if err := l.Remove(); err != nil {
			t.Fatal(err)
		}
	}
	var got value
	if err := d.Read("one", 1, &got); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after Remove: %v", err)
	}
	// The lock file alone keeps the name taken, and so does a record alone.
	if _, err := d.Reserve("one"); !errors.Is(err, ErrTaken) {
		t.Errorf("with a lock file: %v", err)
	}
	if err := d.root.WriteFile("two.json", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Reserve("two"); !errors.Is(err, ErrTaken) {
		t.Errorf("with a record only: %v", err)
	}
	l.Close()
	if err := l.Remove(); err == nil {
		t.Error("Remove without the lock")
	}
}

// A record can be removed between the look at its name and the open.
func TestOpenWhileRemoved(t *testing.T) {
	d := open(t, filepath.Join(t.TempDir(), "state"))
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			d.root.WriteFile("one.tmp", nil, 0o600)
			d.root.Rename("one.tmp", "one.json")
			d.root.Remove("one.json")
		}
	}()
	defer func() { close(stop); <-done }()
	for range 50000 {
		f, err := d.open("one.json", os.O_RDONLY)
		if err == nil {
			f.Close()
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestOpenExistingRoot(t *testing.T) {
	base := t.TempDir()
	missingParent := filepath.Join(base, "missing-parent")
	for _, missing := range []string{filepath.Join(base, "missing"), filepath.Join(missingParent, "work")} {
		if root, err := OpenExistingRoot(missing); !errors.Is(err, fs.ErrNotExist) || root != nil {
			t.Fatalf("missing %s: %v, %v", missing, root, err)
		}
		if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("missing directory %s was created: %v", missing, err)
		}
	}
	if _, err := os.Lstat(missingParent); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing parent directory %s was created: %v", missingParent, err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if root, err := OpenExistingRoot(filepath.Join(file, "work")); !errors.Is(err, errIO) || root != nil {
		t.Fatalf("non-directory parent: %v, %v", root, err)
	}

	dir := filepath.Join(base, "dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fsync = (*os.File).Sync })
	fsync = func(*os.File) error {
		t.Fatal("OpenExistingRoot must not call fsync")
		return nil
	}
	root, err := OpenExistingRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	root.Close()

	link := filepath.Join(base, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExistingRoot(link); !errors.Is(err, errUnsafe) {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExistingRoot(dir); !errors.Is(err, errUnsafe) {
		t.Fatalf("writable: %v", err)
	}
	for _, bad := range []string{"", "relative", dir + "/"} {
		if _, err := OpenExistingRoot(bad); !errors.Is(err, errPath) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}
