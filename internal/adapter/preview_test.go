package adapter

import (
	"context"
	"crypto/sha256"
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

// Porcelain v1 -z lists the destination first; never split paths on whitespace.
func changes(raw []byte) ([]contract.Change, bool) {
	out := []contract.Change{}
	for rest := string(raw); rest != ""; {
		line, tail, ok := strings.Cut(rest, "\x00")
		if !ok || len(line) < 4 || line[2] != ' ' {
			return nil, false
		}
		c := contract.Change{Status: line[:2], Path: line[3:]}
		rest = tail
		if strings.ContainsAny(c.Status, "RC") {
			c.From, rest, ok = strings.Cut(rest, "\x00")
			if !ok || c.From == "" {
				return nil, false
			}
		}
		out = append(out, c)
	}
	return out, true
}

// Hash the logical index and actual working files separately. The fixture
// owns the entire tree. Do not follow links or include Git administrative data.
func fingerprint(path, base string, index, status []byte) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%s %x %x\n", base, sha256.Sum256(index), sha256.Sum256(status))
	err := filepath.WalkDir(path, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || name == filepath.Join(path, ".git") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var content []byte
		switch {
		case info.Mode().IsRegular():
			content, err = os.ReadFile(name)
		case info.Mode()&os.ModeSymlink != 0:
			var target string
			target, err = os.Readlink(name)
			content = []byte(target)
		default:
			return fs.ErrInvalid
		}
		fmt.Fprintf(h, "%q %o %x\n", strings.TrimPrefix(name, path), info.Mode(), sha256.Sum256(content))
		return err
	})
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

func (s *sandbox) preview(ctx context.Context, id Identity, handle string) contract.Response {
	return contract.Preview(ctx, func(ctx context.Context, req contract.PreviewRequest) contract.Response {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.previewLocked(ctx, id, req)
	}, 1, fmt.Appendf(nil, `{"handle":%q}`, handle))
}

func (s *sandbox) previewLocked(ctx context.Context, id Identity, req contract.PreviewRequest) contract.Response {
	path := s.resolveLocked(id, req.Handle)
	refused := contract.Response{Version: req.Version, Outcome: contract.Refused}
	if path == "" {
		return refused
	}
	base := s.lanes[req.Handle].base
	head, err := gitFixture(ctx, path, "rev-parse", "--verify", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(head)) != base {
		return refused
	}
	raw, err := gitFixture(ctx, path, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--find-renames").Output()
	list, ok := changes(raw)
	if err != nil || !ok {
		return refused
	}
	index, err := gitFixture(ctx, path, "ls-files", "--stage", "-z").Output()
	if err != nil {
		return refused
	}
	snapshot, err := fingerprint(path, base, index, raw)
	if err != nil {
		return refused
	}
	required := []contract.Requirement{{Name: "test", Evidence: "missing"}}
	for _, c := range list {
		if strings.HasPrefix(c.Path, "docs/") || strings.HasPrefix(c.From, "docs/") {
			required = append(required, contract.Requirement{Name: "docs", Evidence: "missing"})
			break
		}
	}
	return contract.Response{Version: req.Version, Outcome: contract.OK, Data: contract.Report{
		Workspace: contract.Workspace{Handle: req.Handle, Repository: "sample", Base: base},
		Snapshot:  snapshot, Changes: list, Requirements: required,
	}}
}

func TestPreview(t *testing.T) {
	owner, other := Identity{1}, Identity{2}
	s := newSandbox(t, owner, other)
	repo := filepath.Join(s.root, "sample.git")
	base := gitOutput(t, repo, "rev-parse", "main")
	w, ok := s.prepare(t.Context(), owner, "sample", base).Data.(contract.Workspace)
	if !ok {
		t.Fatal("preparation failed")
	}
	path := s.resolve(owner, w.Handle)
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
		if !ok || res.Outcome != contract.OK || r.Workspace != w {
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
