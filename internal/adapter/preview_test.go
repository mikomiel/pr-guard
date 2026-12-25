package adapter

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

func (s *fixture) preview(ctx context.Context, id Identity, handle string) contract.Response {
	return contract.Preview(ctx, func(ctx context.Context, req contract.PreviewRequest) contract.Response {
		return s.Preview(ctx, caller(id), req)
	}, 1, fmt.Appendf(nil, `{"handle":%q}`, handle))
}

func TestPreview(t *testing.T) {
	owner, other := Identity{1}, Identity{2}
	s := newSandbox(t, owner, other)
	repo := filepath.Join(s.root, "sample.git")
	base := gitOutput(t, repo, "rev-parse", "main")
	w, ok := s.prepare(t.Context(), owner, "sample", base).Data.(contract.Prepared)
	if !ok {
		t.Fatal("preparation failed")
	}
	path := s.Resolve(owner, w.Handle)
	if path == "" {
		t.Fatal("missing workspace")
	}
	remote := filepath.Join(s.root, "remote.git")
	gitOutput(t, s.root, "clone", "--bare", "--no-local", repo, remote)
	gitOutput(t, path, "remote", "add", "origin", remote)
	read := func() contract.Report {
		t.Helper()
		res := s.preview(t.Context(), owner, w.Handle)
		r, ok := res.Data.(contract.Report)
		if !ok || res.Outcome != contract.OK || r.Workspace != w.Workspace {
			t.Fatalf("bad preview: %+v", res)
		}
		return r
	}
	if clean := read(); len(clean.Changes) != 0 || len(clean.Requirements) != 1 {
		t.Fatal(clean)
	}
	write := func(name, data string) {
		must(t, os.WriteFile(filepath.Join(path, name), []byte(data), 0600))
	}
	write("added", "first")
	gitOutput(t, path, "add", "added")
	write("added", "second")
	write("note", "edited")
	gitOutput(t, path, "mv", "docs/guide", "new name")
	must(t, os.Remove(filepath.Join(path, "remove")))
	must(t, os.Mkdir(filepath.Join(path, "sub"), 0700))
	write("sub/a\nb", "untracked")

	// Force a stat refresh for a clean entry: ordinary git status could
	// otherwise leave the index unchanged even without --no-optional-locks.
	stamp := time.Unix(1000000000, 0)
	must(t, os.Chtimes(filepath.Join(path, "new name"), stamp, stamp))
	before := capture(t, s.root)
	// The whole reply must not reveal that another owner's handle exists.
	if res := s.preview(t.Context(), other, w.Handle); res.Outcome != contract.Refused || res.Data != nil || res != s.preview(t.Context(), other, "unknown") {
		t.Fatal("other owner received preview")
	}
	r := read()
	want := []contract.Change{
		{Status: "AM", Path: "added"}, {Status: "R ", Path: "new name", From: "docs/guide"},
		{Status: " M", Path: "note"}, {Status: " D", Path: "remove"}, {Status: "??", Path: "sub/a\nb"},
	}
	if !slices.Equal(r.Changes, want) || !slices.Equal(r.Requirements, []contract.Requirement{
		{Name: "test", Evidence: "missing"}, {Name: "docs", Evidence: "missing"},
	}) {
		t.Fatalf("unexpected changes or requirements: %+v", r)
	}
	if read().Snapshot != r.Snapshot || capture(t, s.root) != before {
		t.Fatal("preview changed working tree, index or remote")
	}
	// The path list and status codes alone cannot identify stale evidence.
	write("sub/a\nb", "different")
	later := read()
	if !slices.Equal(later.Changes, r.Changes) || later.Snapshot == r.Snapshot {
		t.Fatal("missed untracked content change")
	}
	write("added", "third")
	gitOutput(t, path, "add", "added")
	write("added", "second")
	if staged := read(); !slices.Equal(staged.Changes, r.Changes) || staged.Snapshot == later.Snapshot {
		t.Fatal("missed index-only change")
	}
	gitOutput(t, path, "update-ref", "HEAD", base+"^", base)
	if res := s.preview(t.Context(), owner, w.Handle); res.Outcome != contract.Refused || res.Data != nil {
		t.Fatal("accepted a different checkout under the same handle")
	}
}

// Independent before/after comparison includes the raw linked index and
// all files in both bare repositories, not just the visible refs.
func capture(t *testing.T, root string) string {
	t.Helper()
	var state strings.Builder
	must(t, filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&state, "%q %o %d\n", name, info.Mode(), info.ModTime().UnixNano())
		if !d.IsDir() {
			data, err := os.ReadFile(name)
			fmt.Fprintf(&state, "%q\n", data)
			return err
		}
		return nil
	}))
	return state.String()
}
