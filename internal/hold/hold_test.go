//go:build linux || darwin

package hold

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	bot    = 1 // the account of the write token
	person = 2
)

// fake is one pull request. A fault of a call is used once: "request" loses it
// before it arrives, "reply" after, "refuse" and "fail" change nothing.
type fake struct {
	forge.Writer // the other writes are not used
	h            forge.History
	next         int64
	writes       []string
	fault        map[string]string
	before       map[string]func() // runs once, before a call
	user         int64             // the account of the write token
}

func (f *fake) call(name string, apply func()) error {
	if run := f.before[name]; run != nil {
		delete(f.before, name)
		run()
	}
	fault := f.fault[name]
	delete(f.fault, name)
	switch fault {
	case "refuse":
		return forge.ErrRefused
	case "fail":
		return forge.ErrUnavailable
	case "request":
		return forge.ErrUnknown
	}
	apply()
	if fault == "reply" {
		return forge.ErrUnknown
	}
	return nil
}

func (f *fake) label(user int64, on bool) {
	if f.h.Present != on {
		f.next++
		f.h.Present = on
		f.h.Events = append(f.h.Events, forge.LabelEvent{ID: f.next, User: user, Added: on})
	}
}

func (f *fake) History(context.Context, string, int64, string) (forge.History, error) {
	var out forge.History
	err := f.call("history", func() {
		out = forge.History{Present: f.h.Present, Unusable: f.h.Unusable, Events: slices.Clone(f.h.Events), Comments: slices.Clone(f.h.Comments)}
	})
	return out, err
}

func (f *fake) Comment(_ context.Context, _ string, _ int64, body string) error {
	f.writes = append(f.writes, "comment")
	return f.call("comment", func() {
		f.next++
		f.h.Comments = append(f.h.Comments, forge.Comment{ID: f.next, User: f.user, Body: body})
	})
}

func (f *fake) AddLabel(context.Context, string, int64, string) error {
	f.writes = append(f.writes, "add")
	return f.call("add", func() { f.label(f.user, true) })
}

func (f *fake) RemoveLabel(context.Context, string, int64, string) error {
	f.writes = append(f.writes, "remove")
	return f.call("remove", func() { f.label(f.user, false) })
}

type setup struct {
	t *testing.T
	f *fake
	h Holds
}

func newSetup(t *testing.T) setup {
	f := &fake{user: bot, fault: map[string]string{}, before: map[string]func(){}}
	return setup{t, f, Holds{Reader: f, Writer: f, StateDir: t.TempDir() + "/state", Repository: "o/r", Label: "hold"}}
}

func req(owner string, id int64) Request {
	return Request{Owner: owner, PullRequest: 7, Hold: id}
}

func (s setup) place(owner string, want error) int64 {
	s.t.Helper()
	id, err := s.h.Place(s.t.Context(), req(owner, 0))
	if !errors.Is(err, want) {
		s.t.Fatalf("place %s: %v, want %v", owner, err, want)
	}
	return id
}

func (s setup) release(owner string, id int64, remaining string, want error) {
	s.t.Helper()
	got, err := s.h.Release(s.t.Context(), req(owner, id))
	if !errors.Is(err, want) || got != remaining {
		s.t.Fatalf("release %s: %q, %v; want %q, %v", owner, got, err, remaining, want)
	}
}

// done checks the writes so far and whether the label is on.
func (s setup) done(on bool, writes ...string) {
	s.t.Helper()
	if s.f.h.Present != on || !slices.Equal(s.f.writes, writes) {
		s.t.Fatalf("label %v, writes %q; want %v, %q", s.f.h.Present, s.f.writes, on, writes)
	}
}

func TestPlaceAndRelease(t *testing.T) {
	s := newSetup(t)
	r := req("alice", 0)
	r.Reason = "Wait for the release."
	id, err := s.h.Place(t.Context(), r)
	if err != nil || id < 1 || id > maxID {
		t.Fatal(id, err)
	}
	if body := s.f.h.Comments[0].Body; !strings.HasPrefix(body, marker(id)) || !strings.HasSuffix(body, "Reason: Wait for the release.") {
		t.Fatalf("comment %q", body)
	}
	if again := s.place("alice", nil); again != id {
		t.Fatal("a second hold", again)
	}
	// A confirmed hold needs no comment again, also if a person deleted it.
	s.f.h.Comments = nil
	if again := s.place("alice", nil); again != id {
		t.Fatal("a second hold", again)
	}
	s.done(true, "comment", "add")
	s.release("alice", id, contract.RemainingNone, nil)
	s.release("alice", id, "", ErrNotFound)
	s.done(false, "comment", "add", "remove")
	// The next hold has another ID, and the label is ours again.
	next := s.place("alice", nil)
	if next == id {
		t.Fatal("the ID was used again")
	}
	s.release("alice", next, contract.RemainingNone, nil)
	s.done(false, "comment", "add", "remove", "comment", "add", "remove")
}

func TestOwners(t *testing.T) {
	s := newSetup(t)
	a, b := s.place("alice", nil), s.place("bob", nil)
	s.release("bob", a, "", ErrNotFound)
	s.release("alice", a+1, "", ErrNotFound)
	s.release("no owner", a, "", ErrNotFound)
	s.place("no owner", ErrNotFound)
	s.release("alice", a, contract.RemainingOther, nil)
	s.done(true, "comment", "add", "comment")
	s.release("bob", b, contract.RemainingNone, nil)
	s.done(false, "comment", "add", "comment", "remove")
}

// The label never arrived, but the record of another hold stays.
func TestRemainingWithoutLabel(t *testing.T) {
	s := newSetup(t)
	for _, owner := range []string{"alice", "bob"} {
		s.f.fault["add"] = "fail"
		s.place(owner, ErrUncertain)
	}
	var id int64 // the hold of alice, as its comment shows it
	if _, err := fmt.Sscanf(s.f.h.Comments[0].Body, "<!-- pr-guard:hold:%d -->", &id); err != nil {
		t.Fatal(err)
	}
	s.release("alice", id, contract.RemainingOther, nil)
	s.done(false, "comment", "add", "comment", "add")
}

func TestNoLabel(t *testing.T) {
	s := newSetup(t)
	s.h.Label = ""
	s.place("alice", ErrNotFound)
	s.release("alice", 1, "", ErrNotFound)
	s.held("alice", false, nil)
	s.done(false)
}

func (s setup) held(owner string, want bool, wantErr error) {
	s.t.Helper()
	got, err := s.h.Held(s.t.Context(), owner, 7)
	if got != want || !errors.Is(err, wantErr) {
		s.t.Fatalf("held %s: %v, %v; want %v, %v", owner, got, err, want, wantErr)
	}
}

func TestHeld(t *testing.T) {
	s := newSetup(t)
	// Without a hold of the caller, the forge is not read: the fault stays.
	s.f.fault["history"] = "fail"
	s.held("alice", false, nil)
	delete(s.f.fault, "history")
	s.f.label(person, true)
	s.held("alice", false, nil)
	s.f.label(person, false)
	id := s.place("alice", nil)
	s.held("alice", true, nil)
	s.held("bob", false, nil)
	s.f.fault["history"] = "fail"
	s.held("alice", false, ErrUnavailable)
	// A person removed the label, and put it on again. Held writes nothing.
	s.f.label(person, false)
	s.held("alice", false, nil)
	s.f.label(person, true)
	s.held("alice", false, nil)
	s.release("alice", id, contract.RemainingOther, nil)

	// The label never arrived, so nothing holds the pull request.
	s = newSetup(t)
	s.f.fault["add"] = "request"
	s.place("alice", ErrUncertain)
	s.held("alice", false, nil)
}

func TestLabelOfAPerson(t *testing.T) {
	// It was on before. The account does not matter: we did not ask for it.
	for _, user := range []int64{person, bot} {
		s := newSetup(t)
		s.f.label(user, true)
		id := s.place("alice", nil)
		s.release("alice", id, contract.RemainingOther, nil)
		s.done(true, "comment")
	}
	// Put on between our read and our request.
	s := newSetup(t)
	s.f.before["add"] = func() { s.f.label(person, true) }
	id := s.place("alice", nil)
	s.release("alice", id, contract.RemainingOther, nil)
	s.done(true, "comment", "add")
	// Removed and put on again after ours.
	s = newSetup(t)
	id = s.place("alice", nil)
	s.f.label(person, false)
	s.f.label(person, true)
	s.release("alice", id, contract.RemainingOther, nil)
	s.done(true, "comment", "add")
	// The same, then the caller asks for a hold again: a new one.
	s.f.label(person, false)
	s.f.label(person, true)
	next := s.place("alice", nil)
	s.release("alice", next, contract.RemainingOther, nil)
	s.done(true, "comment", "add", "comment")
}

func TestRemovedByAPerson(t *testing.T) {
	s := newSetup(t)
	id := s.place("alice", nil)
	s.f.label(person, false)
	s.release("alice", id, "", ErrNotFound)
	s.done(false, "comment", "add")
	id = s.place("alice", nil)
	s.f.label(person, false)
	if s.place("alice", nil) == id {
		t.Fatal("the released ID came back")
	}
	s.done(true, "comment", "add", "comment", "add", "comment", "add")
}

func TestCopiedMarker(t *testing.T) {
	s := newSetup(t)
	// Our comment arrives, but no read shows it before a person has copied it.
	s.f.before["add"] = func() { s.f.fault["history"] = "fail" }
	s.place("alice", ErrUncertain)
	copied := s.f.h.Comments[0]
	copied.ID, copied.User = 99, person
	s.f.h.Comments = append(s.f.h.Comments, copied)
	id := s.place("alice", nil)
	s.release("alice", id, contract.RemainingNone, nil)
}

func TestUnreadable(t *testing.T) {
	for name, damage := range map[string]func(*fake){
		"read fails":             func(f *fake) { f.fault["history"] = "fail" },
		"the addition is absent": func(f *fake) { f.h.Events = nil },
		"the removal is absent":  func(f *fake) { f.h.Present = false },
		"the label disagrees":    func(f *fake) { f.label(person, false); f.h.Present = true },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSetup(t)
			id := s.place("alice", nil)
			damage(s.f)
			on := s.f.h.Present
			s.release("alice", id, "", ErrUnavailable)
			s.done(on, "comment", "add")
		})
	}
	// A label of before without any event, gone without one.
	s := newSetup(t)
	s.f.h.Present = true
	id := s.place("alice", nil)
	s.f.h.Present = false
	s.release("alice", id, "", ErrUnavailable)

	// The event of a hold that is not confirmed is absent.
	s = newSetup(t)
	s.f.label(person, true)
	s.f.label(person, false)
	s.f.fault["add"] = "request"
	s.place("alice", ErrUncertain)
	s.f.h.Events = nil
	s.place("alice", ErrUnavailable)

	s = newSetup(t)
	s.f.fault["history"] = "fail"
	s.place("alice", ErrUnavailable)
	s.done(false)
}

func TestReasonNotConfirmed(t *testing.T) {
	s := newSetup(t)
	s.f.fault["comment"] = "request"
	id := s.place("alice", ErrUncertain)
	s.done(true, "comment", "add")
	if again := s.place("alice", nil); again != id {
		t.Fatal("a second hold", again)
	}
	s.done(true, "comment", "add", "comment")
	s.release("alice", id, contract.RemainingNone, nil)

	// Without the comment the label can be ours, so release does not say "other".
	// It writes nothing and says so: a repeat of it alone would not help.
	s = newSetup(t)
	s.f.fault["comment"] = "request"
	id = s.place("alice", ErrUncertain)
	s.release("alice", id, "", ErrNoAccount)
	s.done(true, "comment", "add")
	s.place("alice", nil)
	s.release("alice", id, contract.RemainingNone, nil)

	// The comment of another hold shows our account too.
	s = newSetup(t)
	s.f.fault["comment"] = "request"
	a := s.place("alice", ErrUncertain)
	b := s.place("bob", nil)
	s.release("alice", a, contract.RemainingOther, nil)
	s.release("bob", b, contract.RemainingNone, nil)

	s = newSetup(t)
	s.f.fault["comment"] = "reply"
	s.place("alice", nil)
	s.done(true, "comment", "add")
}

func TestScan(t *testing.T) {
	s := newSetup(t)
	var refusal error = errors.New("refused")
	scans := 0
	r := req("alice", 0)
	r.Scan = func() error { scans++; return refusal }
	place := func(want error) {
		t.Helper()
		if _, err := s.h.Place(t.Context(), r); !errors.Is(err, want) {
			t.Fatal(err, "want", want)
		}
	}
	place(refusal)
	s.done(false)
	if records, err := filepath.Glob(s.h.StateDir + "/holds/*.json"); err != nil || len(records) != 0 {
		t.Fatal(records, err)
	}
	// An unconfirmed hold whose comment did not arrive is scanned again.
	refusal, s.f.fault["comment"] = nil, "request"
	place(ErrUncertain)
	refusal = errors.New("refused now")
	place(refusal)
	s.done(true, "comment", "add")
	refusal = nil
	place(nil)
	// A hold that is there posts nothing, so nothing is scanned.
	refusal, scans = errors.New("refused later"), 0
	place(nil)
	if scans != 0 {
		t.Fatal("scans", scans)
	}
}

// The first add request arrives after the hold was released.
func TestLateAdd(t *testing.T) {
	s := newSetup(t)
	s.f.fault["add"] = "request"
	s.place("alice", ErrUncertain)
	s.release("alice", s.place("alice", nil), contract.RemainingNone, nil)
	s.f.label(bot, true)
	s.held("alice", false, nil)
	s.release("alice", s.place("alice", nil), contract.RemainingOther, nil)
	if !s.f.h.Present {
		t.Fatal("the label is gone")
	}

	// It arrives while a new hold is placed. Then it is the label of that hold,
	// and the release takes it off: the old hold was released, so nobody needs it.
	s = newSetup(t)
	s.f.fault["add"] = "request"
	s.place("alice", ErrUncertain)
	s.release("alice", s.place("alice", nil), contract.RemainingNone, nil)
	s.f.before["add"] = func() { s.f.label(bot, true) }
	b := s.place("bob", nil)
	s.held("bob", true, nil)
	a := s.place("alice", nil)
	s.release("bob", b, contract.RemainingOther, nil)
	if !s.f.h.Present {
		t.Fatal("the label of a hold is gone")
	}
	s.release("alice", a, contract.RemainingNone, nil)
	if s.f.h.Present {
		t.Fatal("the label stays without a hold")
	}
}

// After a change of the label, or a new label of the same name, the history
// lacks the events of a record. Only without the record can a new hold be placed.
func TestEventsGone(t *testing.T) {
	s := newSetup(t)
	s.h.Repository = "Owner/Name"
	id := s.place("alice", nil)
	old := s.f.h
	s.f.h = forge.History{Comments: old.Comments}
	s.release("alice", id, "", ErrUnavailable)
	s.place("alice", ErrUnavailable)
	s.place("bob", ErrUnavailable)
	s.held("alice", false, ErrUnavailable)
	s.done(false, "comment", "add")
	s.f.h = old // The old name again.
	s.release("alice", id, contract.RemainingNone, nil)
	s.place("alice", nil)
	s.f.h = forge.History{}
	sum := sha256.Sum256([]byte("owner/name#7"))
	if err := os.Remove(filepath.Join(s.h.StateDir, "holds", fmt.Sprintf("p-%x.json", sum[:16]))); err != nil {
		t.Fatal(err)
	}
	s.place("bob", nil)
}

func TestLostReplies(t *testing.T) {
	// A lost reply of a write that arrived: the read shows it.
	s := newSetup(t)
	s.f.fault["add"] = "reply"
	id := s.place("alice", nil)
	s.f.fault["remove"] = "reply"
	s.release("alice", id, contract.RemainingNone, nil)
	s.done(false, "comment", "add", "remove")

	// A lost request: uncertain, and the repeat sends it again after a read.
	s = newSetup(t)
	s.f.fault["add"] = "request"
	if id := s.place("alice", ErrUncertain); id != 0 {
		t.Fatal("an ID of an unseen hold", id)
	}
	id = s.place("alice", nil)
	s.f.fault["remove"] = "request"
	s.release("alice", id, contract.RemainingSelf, ErrUncertain)
	s.release("alice", id, contract.RemainingNone, nil)
	s.done(false, "comment", "add", "add", "remove", "remove")

	// The reads after a write fail, as after a crash: the repeat writes nothing.
	s = newSetup(t)
	s.f.before["add"] = func() { s.f.fault["history"] = "fail" }
	s.place("alice", ErrUncertain)
	id = s.place("alice", nil)
	s.done(true, "comment", "add")
	s.f.before["remove"] = func() { s.f.fault["history"] = "fail" }
	s.release("alice", id, "", ErrUncertain)
	s.release("alice", id, "", ErrNotFound)
	s.done(false, "comment", "add", "remove")
}

// Our request is lost while a person removes the label and adds it again. That
// removal does not prove that the request ended.
func TestLostRemovalAndAPerson(t *testing.T) {
	s := newSetup(t)
	id := s.place("alice", nil)
	s.f.before["remove"] = func() { s.f.label(person, false); s.f.label(person, true) }
	s.f.fault["remove"] = "request"
	s.release("alice", id, "", ErrUncertain)
	s.release("alice", id, contract.RemainingOther, nil)
	s.done(true, "comment", "add", "remove")

	// With a reply the request has ended, whoever took the label off.
	s = newSetup(t)
	id = s.place("alice", nil)
	s.f.before["remove"] = func() { s.f.label(person, false) }
	s.release("alice", id, contract.RemainingNone, nil)
}

func TestRefusedWrites(t *testing.T) {
	s := newSetup(t)
	s.f.fault["comment"] = "refuse"
	if id := s.place("alice", forge.ErrRefused); id != 0 {
		t.Fatal(id)
	}
	// No record is left of it.
	b := s.place("bob", nil)
	s.release("bob", b, contract.RemainingNone, nil)

	s = newSetup(t)
	id := s.place("alice", nil)
	s.f.fault["remove"] = "refuse"
	s.release("alice", id, "", forge.ErrRefused)
	s.release("alice", id, contract.RemainingNone, nil)

	// An unusable label is refused before the comment.
	s = newSetup(t)
	s.f.h.Unusable = true
	s.place("alice", forge.ErrRefused)
	s.done(false)
}

func TestFailedAdd(t *testing.T) {
	for _, fault := range []string{"refuse", "fail"} {
		s := newSetup(t)
		for range 2 {
			s.f.fault["add"] = fault
			s.place("alice", ErrUncertain)
		}
		id := s.place("alice", nil)
		if len(s.f.h.Comments) != 1 {
			t.Fatal(fault, "comments", len(s.f.h.Comments))
		}
		s.release("alice", id, contract.RemainingNone, nil)
	}
	// The record cannot be saved after the comment.
	s := newSetup(t)
	var block string
	s.f.before["comment"] = func() {
		records, err := filepath.Glob(s.h.StateDir + "/holds/*.json")
		if err != nil || len(records) != 1 {
			t.Fatal(records, err)
		}
		block = strings.TrimSuffix(records[0], ".json") + ".tmp"
		if err := os.MkdirAll(block+"/x", 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.place("alice", ErrUncertain)
	s.done(false, "comment")
	if err := os.RemoveAll(block); err != nil {
		t.Fatal(err)
	}
	s.place("alice", nil)
	s.done(true, "comment", "add")
}

// A person can use the account of the write token. An add that surely failed
// does not make a later label of that account ours.
func TestFailedAddThenAPersonWithTheSameAccount(t *testing.T) {
	for _, fault := range []string{"refuse", "fail"} {
		s := newSetup(t)
		s.f.fault["add"] = fault
		s.place("alice", ErrUncertain)
		s.f.label(bot, true)
		s.release("alice", s.place("alice", nil), contract.RemainingOther, nil)
		s.done(true, "comment", "add")
	}
}

func TestLostAddThenRemovedByAPerson(t *testing.T) {
	s := newSetup(t)
	s.f.fault["add"] = "request"
	s.place("alice", ErrUncertain)
	b := s.place("bob", nil)
	s.release("bob", b, contract.RemainingOther, nil)
	s.f.label(person, false) // ends the hold of alice too
	c := s.place("carol", nil)
	s.release("carol", c, contract.RemainingNone, nil)

	// The ID of an unconfirmed hold ends with the removal.
	s = newSetup(t)
	s.f.fault["comment"] = "request"
	id := s.place("alice", ErrUncertain)
	s.f.label(person, false)
	s.release("alice", id, "", ErrNotFound)
}

func TestAccountOfTheTokenChanges(t *testing.T) {
	s := newSetup(t)
	a := s.place("alice", nil)
	s.release("alice", a, contract.RemainingNone, nil)
	s.f.user = 3
	a = s.place("alice", nil)
	s.release("alice", a, contract.RemainingNone, nil)

	// A hold of the old account is still recorded when the new one adds.
	s = newSetup(t)
	s.f.fault["add"] = "fail"
	s.place("alice", ErrUncertain)
	s.f.user = 3
	b := s.place("bob", nil)
	a = s.place("alice", nil)
	s.release("alice", a, contract.RemainingOther, nil)
	s.release("bob", b, contract.RemainingNone, nil)
}

// A person was faster than our request, which then made no event. A later label
// of the token's account is not the result of that request.
func TestAddWithoutEvent(t *testing.T) {
	for _, fault := range []string{"", "fail"} { // of the read after the add
		s := newSetup(t)
		s.f.before["add"] = func() {
			s.f.label(person, true)
			s.f.fault["history"] = fault
		}
		if _, err := s.h.Place(t.Context(), req("alice", 0)); (err != nil) != (fault != "") {
			t.Fatal(err)
		}
		s.release("alice", s.place("alice", nil), contract.RemainingOther, nil)
		s.f.label(person, false)
		s.f.label(bot, true)
		s.release("alice", s.place("alice", nil), contract.RemainingOther, nil)
		s.done(true, "comment", "add", "comment")
	}
}

// The first read after the add does not show the label yet.
func TestAddSeenLater(t *testing.T) {
	s := newSetup(t)
	s.f.before["add"] = func() {
		s.f.before["history"] = func() {
			on := s.f.h.Events
			s.f.h.Present, s.f.h.Events = false, nil
			s.f.before["history"] = func() { s.f.h.Present, s.f.h.Events = true, on }
		}
	}
	s.place("alice", ErrUncertain)
	s.release("alice", s.place("alice", nil), contract.RemainingNone, nil)
	s.done(false, "comment", "add", "remove")
}

func TestHoldHardening(t *testing.T) {
	t.Run("present without events after add request", func(t *testing.T) {
		s := newSetup(t)
		s.f.before["add"] = func() {
			s.f.before["history"] = func() {
				s.f.h.Present, s.f.h.Events = true, nil
			}
		}
		s.place("alice", ErrUncertain)
		s.f.h.Present, s.f.h.Events = true, nil
		s.place("alice", ErrUnavailable)
		s.release("alice", 1, "", ErrUnavailable)
		s.done(true, "comment", "add")
	})

	t.Run("damaged until without since", func(t *testing.T) {
		s := newSetup(t)
		dir := filepath.Join(s.h.StateDir, "holds")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, s.h.recordName(7)+".json")
		damaged := `{"version":1,"data":{"actor":0,"asked":0,"since":null,"until":1,"holds":[{"id":1,"owner":"alice","mark":0,"confirmed":false}]}}`
		if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		s.held("alice", false, ErrUnavailable)
		s.place("alice", ErrUnavailable)
		s.release("alice", 1, "", ErrUnavailable)
	})

	t.Run("unconfirmed hold is not held after human label", func(t *testing.T) {
		s := newSetup(t)
		s.f.fault["add"] = "fail"
		s.place("alice", ErrUncertain)
		s.f.label(person, true)
		s.held("alice", false, nil)
	})

	t.Run("unconfirmed hold with unreadable history", func(t *testing.T) {
		s := newSetup(t)
		s.f.fault["add"] = "request"
		s.place("alice", ErrUncertain)
		s.f.fault["history"] = "fail"
		s.held("alice", false, ErrUnavailable)
	})

	t.Run("unconfirmed hold after lost add reply", func(t *testing.T) {
		s := newSetup(t)
		s.f.fault["add"] = "reply"
		s.f.before["add"] = func() { s.f.fault["history"] = "fail" }
		s.place("alice", ErrUncertain)
		s.held("alice", false, ErrUnavailable)
	})
}

func TestHeldWithoutHoldsDir(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &fake{user: bot, fault: map[string]string{}, before: map[string]func(){}}
	h := Holds{Reader: f, Writer: f, StateDir: state, Repository: "o/r", Label: "hold"}
	if got, err := h.Held(t.Context(), "alice", 7); err != nil || got {
		t.Fatalf("Held: %t, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(state, "holds")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("holds subdir was created: %v", err)
	}

	bad := filepath.Join(base, "bad-state")
	if err := errors.Join(os.Mkdir(bad, 0o700), os.Chmod(bad, 0o777)); err != nil {
		t.Fatal(err)
	}
	h.StateDir = bad
	if _, err := h.Held(t.Context(), "alice", 7); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("untrusted state: %v", err)
	}

	h.StateDir = filepath.Join(base, "no-parent", "state")
	if _, err := h.Held(t.Context(), "alice", 7); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing parent state: %v", err)
	}
}
