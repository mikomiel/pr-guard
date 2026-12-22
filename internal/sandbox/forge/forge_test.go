package forge

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

var (
	oldHead = strings.Repeat("a", 40)
	newHead = strings.Repeat("b", 40)
)

func open(t *testing.T) (*Forge, Revision) {
	t.Helper()
	f := &Forge{}
	r := Revision{Repository: "sample", Branch: "work-1", Head: oldHead, Target: "main"}
	if err := f.Push(r.Repository, r.Branch, r.Head); err != nil {
		t.Fatal(err)
	}
	if p, err := f.Open(r, "title", "body"); err != nil || p.Number != 1 || p.Revision != r {
		t.Fatalf("open: %+v, %v", p, err)
	}
	return f, r
}

// Each write is called with the current head, then with a stale one.
var writes = map[string]func(f *Forge, r Revision) (any, error){
	"open": func(f *Forge, r Revision) (any, error) { return f.Open(r, "title", "body") },
	"edit": func(f *Forge, r Revision) (any, error) {
		title := "new title"
		return f.Edit(1, r.Head, Edit{Title: &title})
	},
	"comment": func(f *Forge, r Revision) (any, error) { return f.Comment("alice", 1, r.Head, "hello") },
	"hold":    func(f *Forge, r Revision) (any, error) { return f.Hold("alice", 1, r.Head) },
	"release": func(f *Forge, r Revision) (any, error) { return f.Release(1, r.Head, 1) },
	"rerun":   func(f *Forge, r Revision) (any, error) { return f.Rerun("alice", 1, r.Head, "ci") },
}

func TestWrites(t *testing.T) {
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			var after [3][]PullRequest
			for i, lose := range []func(*Forge){nil, (*Forge).LoseReply, (*Forge).LoseRequest} {
				f, r := open(t)
				if name == "release" {
					if _, err := f.Hold("alice", 1, r.Head); err != nil {
						t.Fatal(err)
					}
				}
				before, count := f.PullRequests(), f.Writes()
				if lose != nil {
					lose(f)
				}
				// A refused write changes nothing and does not use up the loss.
				stale := r
				stale.Head = newHead
				if _, err := write(f, stale); !errors.Is(err, ErrStale) || f.Writes() != count ||
					!reflect.DeepEqual(f.PullRequests(), before) {
					t.Fatalf("stale head: %v", err)
				}
				got, err := write(f, r)
				if lose != nil && (err != ErrLost || !reflect.ValueOf(got).IsZero()) {
					t.Fatalf("lost result: %+v, %v", got, err)
				}
				if i == 2 {
					if f.Writes() != count || !reflect.DeepEqual(f.PullRequests(), before) {
						t.Fatal("lost request changed the forge")
					}
					got, err = write(f, r)
				}
				if i != 1 && (err != nil || reflect.ValueOf(got).IsZero()) {
					t.Fatalf("missing result: %+v, %v", got, err)
				}
				after[i] = f.PullRequests()
				if f.Writes() != count+1 || reflect.DeepEqual(after[i], before) {
					t.Fatal("change not applied exactly once")
				}
			}
			if !reflect.DeepEqual(after[0], after[1]) || !reflect.DeepEqual(after[0], after[2]) {
				t.Fatalf("a loss changed the outcome: %+v", after)
			}
		})
	}
}

func TestStateFollowsHead(t *testing.T) {
	f, r := open(t)
	other := Revision{Repository: "fork", Branch: r.Branch, Head: oldHead, Target: "main"}
	if err := f.Push(other.Repository, other.Branch, other.Head); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Open(other, "other", ""); err != nil {
		t.Fatal(err)
	}
	c, err := f.Comment("alice", 1, oldHead, "hello")
	if err != nil {
		t.Fatal(err)
	}
	h, err := f.Hold("alice", 1, oldHead)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Rerun("bob", 1, oldHead, "ci")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Finish(run.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.Push(r.Repository, r.Branch, newHead[:7]); err == nil {
		t.Fatal("accepted a short commit ID")
	}
	if err := f.Push(r.Repository, r.Branch, newHead); err != nil {
		t.Fatal(err)
	}
	body := "new body"
	if _, err := f.Edit(1, newHead, Edit{Body: &body}); err != nil {
		t.Fatal(err)
	}
	r.Head = newHead
	want := []PullRequest{
		{Revision: r, Number: 1, Title: "title", Body: body,
			Comments: []Comment{{ID: c.ID, Author: "alice", Head: oldHead, Body: "hello"}},
			Holds:    []Hold{{ID: h.ID, Owner: "alice", Head: oldHead}},
			Runs:     []Run{{ID: run.ID, Requester: "bob", Head: oldHead, Kind: "ci"}}},
		{Revision: other, Number: 2, Title: "other"},
	}
	got := f.PullRequests()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// Changing a returned copy must not reach the forge.
	got[0].Comments[0].Body = "changed"
	got[0].Holds[0].Owner = "changed"
	got[0].Runs[0].Active = true
	if !reflect.DeepEqual(f.PullRequests(), want) {
		t.Fatal("returned state is shared")
	}
}

func TestNotFound(t *testing.T) {
	f, r := open(t)
	missing := r
	missing.Branch = "work-2"
	_, opened := f.Open(missing, "", "")
	_, low := f.Hold("alice", 0, oldHead)
	_, high := f.Hold("alice", 2, oldHead)
	_, released := f.Release(1, oldHead, 1)
	for i, err := range []error{opened, low, high, released, f.Finish(1)} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("case %d: %v", i, err)
		}
	}
	if f.Writes() != 1 {
		t.Fatal("failed request counted as a write")
	}
}
