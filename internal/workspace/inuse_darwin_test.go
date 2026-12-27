package workspace

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func hide() bool { return false }

// watch changes nothing here: lsof makes the list.
func watch(*testing.T) func(...int) { return func(...int) {} }

// Without the files of the walk, only the name that lsof gives can count.
func TestInUseByName(t *testing.T) {
	dir, _, _ := useTree(t)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	useStart(t, "wait", "/", filepath.Join(dir, "sub", "note"))
	l := &look{ctx: context.Background(), path: resolved, left: useEntries}
	if count, err := l.programs(); count != 1 || err != nil {
		t.Fatalf("used: %d, %v", count, err)
	}
}

func TestInUseWithoutLsof(t *testing.T) {
	dir, _, info := useTree(t)
	path := lsofPath
	t.Cleanup(func() { lsofPath = path })
	for _, broken := range []string{"/nonexistent/lsof", "/usr/bin/false", "/usr/bin/true"} {
		lsofPath = broken
		if _, err := inUse(context.Background(), dir, info); !errors.Is(err, errUseUnknown) {
			t.Fatalf("%s: %v", broken, err)
		}
	}
}
