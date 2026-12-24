package sandbox

import (
	"os"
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
