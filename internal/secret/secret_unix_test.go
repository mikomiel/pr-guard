//go:build unix

package secret

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func write(t *testing.T, content string, perm fs.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), marker)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil { // Not limited by the umask.
		t.Fatal(err)
	}
	return path
}

func shell(script string) Source {
	return Source{Command: []string{"/bin/sh", "-c", script, marker}, Limit: 5 * time.Second}
}

// check reads s. want is the token, or else a part of the error.
func check(t *testing.T, s Source, ok bool, want string) {
	t.Helper()
	token, err := Read(context.Background(), s)
	switch {
	case ok && (err != nil || token.Reveal() != want):
		t.Errorf("want a token of %d bytes, got %d bytes and error %v", len(want), len(token.Reveal()), err)
	case !ok && (err == nil || !strings.Contains(err.Error(), want) || token.Reveal() != ""):
		t.Errorf("want error %q, got %v", want, err)
	}
	if err != nil {
		noMarker(t, err.Error())
	}
}

func TestValue(t *testing.T) {
	const invalid = "not one line"
	long := strings.Repeat("a", maxSize)
	for _, tc := range []struct {
		content string
		ok      bool
		want    string
	}{
		{marker, true, marker},
		{marker + "\n", true, marker},
		{marker + "\r\n", true, marker},
		{"!~\n", true, "!~"},
		{long, true, long},
		{long + "a", false, "4 KiB"},
		{"", false, invalid},
		{"\n", false, invalid},
		{marker + "\n\n", false, invalid},
		{marker + "\r", false, invalid},
		{marker + "\n" + marker, false, invalid},
		{marker + " ", false, invalid},
		{" " + marker, false, invalid},
		{marker + "\t", false, invalid},
		{marker + "\x00", false, invalid},
		{marker + "\x7f", false, invalid},
		{marker + "é", false, invalid},
	} {
		path := write(t, tc.content, 0o600)
		check(t, Source{File: path}, tc.ok, tc.want)
		check(t, Source{Command: []string{"/bin/cat", path}, Limit: 5 * time.Second}, tc.ok, tc.want)
	}
}

func TestFile(t *testing.T) {
	for perm, ok := range map[fs.FileMode]bool{0o600: true, 0o400: true, 0o640: false, 0o604: false, 0o620: false, 0o601: false} {
		path := write(t, marker, perm)
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		want := "other users have access"
		if ok {
			want = marker
		}
		check(t, Source{File: path}, ok, want)
		check(t, Source{File: link}, ok, want)
	}
	check(t, Source{File: filepath.Join(t.TempDir(), marker)}, false, "does not exist")
	check(t, Source{File: write(t, marker, 0o600) + "/" + marker}, false, "cannot open")
	check(t, Source{File: t.TempDir()}, false, "not a regular file")
	pipe := filepath.Join(t.TempDir(), marker)
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	check(t, Source{File: pipe}, false, "not a regular file") // Nothing writes to it.
}

func TestOwner(t *testing.T) {
	for _, tc := range []struct {
		owner, user uint32
		ok          bool
	}{{1000, 1000, true}, {0, 1000, true}, {1001, 1000, false}, {1000, 0, false}} {
		if err := private(tc.owner, tc.user, 0o600); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestCommandSetting(t *testing.T) {
	t.Setenv("PR_GUARD_TEST_PASSED", marker)
	t.Setenv("PR_GUARD_TEST_KEPT", marker)
	// The shell itself can add the names that grep removes.
	names := shell(`env | sed 's/=.*//' | grep -vxE 'PWD|OLDPWD|SHLVL|_' | sort | tr '\n' ,`)
	names.Env = []string{"PR_GUARD_TEST_PASSED", "PR_GUARD_TEST_NOT_SET"}
	check(t, names, true, "PATH,PR_GUARD_TEST_PASSED,")
	value := shell(`printf %s "$PR_GUARD_TEST_PASSED"`)
	value.Env = names.Env
	check(t, value, true, marker)
	check(t, shell(`printf %s "$PATH"`), true, "/usr/local/bin:/usr/bin:/bin")
	check(t, shell(`pwd`), true, "/")
	check(t, shell(`cat; echo end-of-input`), true, "end-of-input")
}

func TestCommandFails(t *testing.T) {
	// The process of the test must not get the output of the command.
	seen, err := os.Create(filepath.Join(t.TempDir(), "seen"))
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = seen, seen
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()

	check(t, shell(`echo "$0"; echo "$0" >&2; exit 3`), false, "exit status 3")
	check(t, shell(`echo "$0" >&2`), false, "not one line")
	check(t, Source{Command: []string{filepath.Join(t.TempDir(), marker)}, Limit: time.Second}, false, "cannot start")
	// Much more than a pipe holds, so a command that blocks would time out.
	check(t, shell(`head -c 1000000 /dev/zero | tr '\0' a`), false, "more than 4 KiB")

	raw, err := os.ReadFile(seen.Name())
	if err != nil {
		t.Fatal(err)
	}
	noMarker(t, string(raw))
}

func TestCommandLimit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	// The child inherits the trap and holds stdout open.
	s := shell(`trap '' TERM; echo "$0"; sleep 30 & echo $! > "$1"; wait`)
	s.Command, s.Limit = append(s.Command, pidFile), 200*time.Millisecond
	start := time.Now()
	_, err := Read(context.Background(), s)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error: %v", err)
	}
	noMarker(t, err.Error())
	if took := time.Since(start); took > s.Limit+stopGrace+time.Second {
		t.Errorf("took %v", took)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	// The system can need a moment to remove a killed process.
	for end := time.Now().Add(time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the child still runs")
		}
	}
}

func TestCommandCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := Read(ctx, shell(`sleep 30`))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error: %v", err)
	}
	noMarker(t, err.Error())
}
