package sandbox

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
)

func TestPreviewForPublication(t *testing.T) {
	p := newPublisher(t)
	p.Inputs = []contract.Input{{Name: "risk", Description: "What can go wrong.", Required: true}}
	seen := map[string]bool{}
	see := func(tip string, changes int) {
		t.Helper()
		res := p.preview(alice, "work-1")
		r, ok := res.Data.(contract.Report)
		if !ok || r.Tip != tip || len(r.Changes) != changes || !reflect.DeepEqual(r.Inputs, p.Inputs) {
			t.Fatalf("got %+v, want tip %s and %d changes", res, tip, changes)
		}
		if seen[r.Snapshot] {
			t.Fatal("the snapshot did not change")
		}
		seen[r.Snapshot] = true
	}
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := Git(t.Context(), dir, args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	see(p.base, 1)
	git(p.Remote, "update-ref", "-d", p.Ref)
	see("absent", 1)
	git(p.ownership.Resolve(alice, "work-1"), "reset", "--hard")
	see("absent", 0) // A clean workspace also has a preview.

	if err := os.Rename(p.Remote, p.Remote+"-moved"); err != nil {
		t.Fatal(err)
	}
	if res := p.preview(alice, "work-1"); res.Outcome != contract.Refused {
		t.Fatalf("an unreadable remote does not prove that the branch is absent: %+v", res)
	}
}

func TestPublishNamesMissingChecks(t *testing.T) {
	p := newPublisher(t)
	p.Checks["test"] = "failed"
	res := p.publish(alice)
	if res.Outcome != contract.Refused || res.Reason != contract.RequirementsNotMet || res.Problems == nil ||
		!reflect.DeepEqual(*res.Problems, []contract.ProblemEntry{{Message: "Check test has not passed for this snapshot."}}) || p.Commits != 0 {
		t.Fatalf("got %+v", res)
	}
}

func TestPreviewRefusesPathsOutsideTheContract(t *testing.T) {
	for _, name := range []string{"vendor/", "not-utf8-\xff"} {
		p := newPublisher(t)
		path := filepath.Join(p.ownership.Resolve(alice, "work-1"), name)
		if name == "vendor/" {
			// Git lists a nested repository as one path that ends with a slash.
			if out, err := Git(t.Context(), p.ownership.root, "clone", "--no-local", "sample.git", path).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		} else if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Logf("%q: %v", name, err) // Not every file system accepts it.
			continue
		}
		if res := p.preview(alice, "work-1"); res.Outcome != contract.Refused {
			t.Fatalf("%q: got %+v", name, res)
		}
	}
}

// Something can change the workspace while publish runs its checks.
func TestPublishRefusesALateEdit(t *testing.T) {
	p := newPublisher(t)
	dir := p.ownership.Resolve(alice, "work-1")
	p.BeforeCommit = func() {
		if err := os.WriteFile(filepath.Join(dir, "secret.env"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := Git(t.Context(), dir, "add", "secret.env").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	got := p.publish(alice)
	if got.Outcome != contract.Refused || got.Reason != contract.StaleRevision || got.Field != "snapshot" || p.Commits != 0 || p.tip() != p.base {
		t.Fatalf("got %+v", got)
	}
}
