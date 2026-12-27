//go:build unix

package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/store"
)

func TestStartRejectsUnsafeDirectories(t *testing.T) {
	for _, kind := range []string{"symlink state_dir", "symlink checks", "writable checks"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			tmp := filepath.Dir(f.Repo)
			marker := filepath.Join(tmp, "ran")
			var checkDir, watchDir string
			switch kind {
			case "symlink state_dir":
				realState := filepath.Join(tmp, "real-state")
				if err := os.Mkdir(realState, 0o700); err != nil {
					t.Fatal(err)
				}
				stateLink := filepath.Join(tmp, "state-link")
				if err := os.Symlink(realState, stateLink); err != nil {
					t.Fatal(err)
				}
				checkDir = filepath.Join(stateLink, "checks")
				watchDir = filepath.Join(realState, "checks")
			case "symlink checks":
				stateDir := filepath.Join(tmp, "state")
				target := filepath.Join(tmp, "target")
				if err := os.Mkdir(stateDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
				checkDir = filepath.Join(stateDir, "checks")
				if err := os.Symlink(target, checkDir); err != nil {
					t.Fatal(err)
				}
				watchDir = target
			case "writable checks":
				stateDir := filepath.Join(tmp, "state")
				if err := os.Mkdir(stateDir, 0o700); err != nil {
					t.Fatal(err)
				}
				checkDir = filepath.Join(stateDir, "checks")
				if err := os.Mkdir(checkDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(checkDir, 0o777); err != nil {
					t.Fatal(err)
				}
				watchDir = checkDir
			}
			f.Dir = checkDir
			c := Check{Name: "scan", Stage: "check", Args: []string{"/bin/sh", "-c", "touch '" + marker + "'; " + passed}, Limit: 5 * time.Second}
			if _, err := f.Run(t.Context(), c, f.ids("add")); err == nil {
				t.Fatalf("%s: expected error", kind)
			}
			if _, err := os.Lstat(marker); err == nil {
				t.Fatalf("%s: command ran", kind)
			}
			if matches, _ := filepath.Glob(filepath.Join(watchDir, "run-*")); len(matches) != 0 {
				t.Fatalf("%s: left run dirs %v", kind, matches)
			}
		})
	}
}

func TestSweepDoesNotFollowRunSymlink(t *testing.T) {
	f := newFixture(t)
	outside := filepath.Join(filepath.Dir(f.Repo), "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(outside, 0o700) })
	if err := os.Mkdir(f.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.Dir, "run-stale")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	c := script(passed)
	if res, err := f.Run(t.Context(), c, f.ids("add")); err != nil || !res.Passed {
		t.Fatal(res, err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("stale symlink stayed: %v", err)
	}
	info, err := os.Lstat(outside)
	if err != nil || info.Mode().Perm() != 0o500 {
		t.Fatalf("outside modified: %v %v", info, err)
	}
	root, err := store.OpenRoot(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	root.Close()
}

func TestOneLineStripsInvisible(t *testing.T) {
	if got := oneLine("bad\u202E\u200Btext\u2028line\u2029\U000E0041\uFE0F"); got != "badtext line" {
		t.Fatalf("got %q", got)
	}
	for _, invisible := range []string{"\u200B\u202E", "\U000E0041\uFE0F", "\u2028\u2029\x1b"} {
		if got := oneLine(invisible); got != "" {
			t.Fatalf("%q: got %q, want empty", invisible, got)
		}
		raw := `{"version":1,"result":"refused","text":"` + strings.ReplaceAll(invisible, "\x1b", `\u001b`) + `"}`
		if _, err := parse([]byte(raw)); err == nil {
			t.Fatalf("parse accepted %q", invisible)
		}
		if _, _, err := parseTexts([]byte(raw), false); err == nil {
			t.Fatalf("parseTexts accepted %q", invisible)
		}
	}
}
