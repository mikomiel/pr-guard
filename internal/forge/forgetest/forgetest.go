// Package forgetest has the tests that every driver of a forge passes. A driver
// gives a fake server of its forge. A driver that only reads calls only
// TestReader. Only test files import this package.
//
// The fakes do not check all of a request. A driver also tests the exact request
// of each write.
package forgetest

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/checks"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	// The driver under test uses these tokens.
	ReadToken  = "synthetic-marker"
	WriteToken = "synthetic-write-marker"
	// Text is in every error answer of a fake, as the words of the server.
	Text = "synthetic-server-text"

	// A fake holds one pull request: from Head into Base, with the commit Commit
	// and another title and description than Title and Body. It is open and a
	// draft if a Case of a reader does not say another thing.
	Repo   = "o/r"
	Number = 7
	Commit = "0123456789abcdef0123456789abcdef01234567"
	Head   = "topic"
	Base   = "main"
	Title  = "T"
	Body   = "B"

	// The repository of a writer fake has these labels, in this order, and
	// lists at most two in a page. The pull request has KeepLabel and OldLabel.
	// Another client adds LateLabel to it when a label write arrives.
	KeepLabel = "bug"
	OldLabel  = "hold"
	NewLabel  = "ready"
	LateLabel = "triage"

	// Two states that a Case can give a review beside the Review constants. For
	// NotSubmitted a fake says what its forge says of a review that is not
	// submitted, and for UnknownState a word that the forge does not have.
	NotSubmitted = "not submitted"
	UnknownState = "unknown"
)

// Fault is what a fake does wrong. For a writer it is about the write, and the
// reads before the write are good.
type Fault int

const (
	None    Fault = iota
	Missing       // answers that there is no such thing
	Denied        // answers that the token may not do this
	ServerError
	LostRequest // drops the connection and does nothing
	Redirect    // redirects to Case.Redirect; a write is made first

	// Reads only.
	NoData // answers success with JSON null for the data
	// The pages after the first are empty, and say that more follow if the forge
	// says that for a page. A list that the driver reads with one request lacks
	// the rows after the first page.
	MissingPage
	FailedPage   // the pages after the first are server errors
	RepeatedPage // the pages after the first repeat the first
	MovingTotal  // the first total is right, later ones count the entries given so far

	// Writes only.
	Refused    // answers that it does not make this change
	LostReply  // makes the change and drops the connection
	Ignored    // answers success and changes nothing
	Unreadable // answers success; later reads are not valid
	TitleOnly  // answers success and changes only the title of a pull request
	BodyOnly   // answers success and changes only the description
)

var faultNames = [...]string{"none", "missing", "denied", "server error", "lost request", "redirect",
	"no data", "missing page", "failed page", "repeated page", "moving total",
	"refused", "lost reply", "ignored", "unreadable", "title only", "body only"}

func (f Fault) String() string { return faultNames[f] }

// Case is one state of a fake. A fake answers only for Repo, Number and Commit,
// and has no such thing for another one.
type Case struct {
	Fault Fault
	// A fake gives at most two rows in a page of a list that the driver reads in
	// pages.
	//
	// Entries of Commit, the oldest first, without IDs. A name can have several:
	// a later one replaces the earlier ones, and the forge says so.
	Entries []forge.Status
	// Reviews of the pull request, the oldest first, without IDs. An empty
	// Commit is a review of no commit. Every fake says each kind of review; for
	// a forge that lacks one, change the suite first.
	Reviews  []forge.Review
	State    string // of the pull request, a contract.State constant; empty is open
	Ready    bool   // the pull request is not a draft
	Redirect string // the address for the fault Redirect
	// Stall, if not nil, runs before the fake answers: every request of a
	// reader, or every write of a writer.
	Stall func()
}

// Server is a fake that runs.
type Server struct {
	Address string
	Writes  func() int      // the write requests that arrived
	Labels  func() []string // the labels of the pull request now
	// Whole says that the Fault of the Case cannot cut the reviews: the driver
	// reads them with one request, or the forge has no such total. The suite
	// then skips that test. A fake of a reader sets it.
	Whole bool
}

var entries = []forge.Status{
	{Name: "unit", Conclusion: contract.ConclusionSuccess},
	{Name: "lint", Conclusion: contract.ConclusionPending},
	{Name: "unit", Conclusion: contract.ConclusionFailure},
	{Name: "docs", Conclusion: contract.ConclusionCanceled},
	{Name: "scan", Conclusion: contract.ConclusionSkipped},
	{Name: "lint", Conclusion: contract.ConclusionSuccess},
}

// reviews has each kind of review. They fill several pages.
var reviews = []forge.Review{
	{State: forge.ReviewChangesRequested, Commit: Commit, Body: "no", LineComments: 1},
	{State: forge.ReviewApproved, Commit: Commit},
	{State: forge.ReviewComment, Commit: Commit, LineComments: 2},
	{State: forge.ReviewChangesRequested, Commit: Commit, Dismissed: true, Body: "old"},
	{State: NotSubmitted, Commit: Commit, Body: "draft", LineComments: 1},
	{State: forge.ReviewComment, Body: "of no commit"},
}

// lines is one review with more comments on lines than a page has.
var lines = []forge.Review{{State: forge.ReviewComment, Commit: Commit, LineComments: 5}}

// comparable gives the reviews as a caller can compare them: the oldest first
// by ID, without IDs. A forge need not say what a dismissed review was.
func comparable(t *testing.T, got []forge.Review) []forge.Review {
	t.Helper()
	got = slices.Clone(got)
	slices.SortFunc(got, func(a, b forge.Review) int { return cmp.Compare(a.ID, b.ID) })
	var last int64
	for i := range got {
		if got[i].ID <= last {
			t.Errorf("review ID %d after %d", got[i].ID, last)
		}
		last, got[i].ID = got[i].ID, 0
		if got[i].Dismissed {
			if !slices.Contains([]string{forge.ReviewApproved, forge.ReviewComment, forge.ReviewChangesRequested}, got[i].State) {
				t.Errorf("state %q of a dismissed review", got[i].State)
			}
			got[i].State = ""
		}
	}
	return got
}

// submitted is what a driver must give for the reviews of a Case.
func submitted(all []forge.Review) []forge.Review {
	var want []forge.Review
	for _, r := range all {
		if r.State == NotSubmitted {
			continue
		}
		if r.Dismissed {
			r.State = ""
		}
		want = append(want, r)
	}
	return want
}

// newest has the entry of each name that counts for a caller, without its ID.
func newest(entries []forge.Status) map[string]forge.Status {
	all := checks.Newest(entries)
	for name, entry := range all {
		entry.ID = 0
		all[name] = entry
	}
	return all
}

// TestReader tests the reader that open makes for a fake.
func TestReader(t *testing.T, open func(*testing.T, Case) (forge.Reader, Server)) {
	pull := func(ctx context.Context, r forge.Reader) (bool, error) {
		got, err := r.Pull(ctx, Repo, Number)
		return got == forge.Pull{}, err
	}
	statuses := func(ctx context.Context, r forge.Reader) (bool, error) {
		got, err := r.Statuses(ctx, Repo, Commit)
		return got == nil, err
	}
	reviewList := func(ctx context.Context, r forge.Reader) (bool, error) {
		got, err := r.Reviews(ctx, Repo, Number)
		return got == nil, err
	}
	// A driver that never stops reading fails the test of its fault.
	deadline := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		return ctx
	}
	// A failed read gives no part of an answer.
	fails := func(t *testing.T, fault Fault, read func(context.Context, forge.Reader) (bool, error), want ...error) {
		t.Helper()
		redirect := elsewhere(t)
		r, s := open(t, Case{Fault: fault, Entries: entries, Reviews: reviews, Redirect: redirect})
		empty, err := read(deadline(t), r)
		if !empty {
			t.Error("a part of an answer with an error")
		}
		check(t, s, err, want...)
		if errors.Is(err, forge.ErrNotFound) != (fault == Missing) {
			t.Errorf("not found: %v", err)
		}
	}

	for name, read := range map[string]func(context.Context, forge.Reader) (bool, error){"pull": pull, "statuses": statuses, "reviews": reviewList} {
		for fault, want := range map[Fault]error{
			Missing: forge.ErrNotFound, Denied: forge.ErrNotPermitted, ServerError: forge.ErrUnavailable,
			LostRequest: forge.ErrUnavailable, Redirect: forge.ErrUnavailable, NoData: forge.ErrInvalid,
		} {
			t.Run(name+"/"+fault.String(), func(t *testing.T) { fails(t, fault, read, want) })
		}
		for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(name+"/"+want.Error(), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				if want == context.DeadlineExceeded {
					ctx, cancel = context.WithTimeout(t.Context(), 20*time.Millisecond)
				}
				defer cancel()
				release := make(chan struct{})
				r, s := open(t, Case{Stall: func() {
					if want == context.Canceled {
						cancel()
					}
					<-release
				}})
				defer close(release)
				empty, err := read(ctx, r)
				if !empty {
					t.Error("a part of an answer with an error")
				}
				check(t, s, err, want)
			})
		}
	}
	for _, fault := range []Fault{MissingPage, FailedPage, RepeatedPage, MovingTotal} {
		t.Run("statuses/"+fault.String(), func(t *testing.T) {
			fails(t, fault, statuses, forge.ErrUnavailable, forge.ErrInvalid)
		})
	}
	for _, state := range []string{contract.StateOpen, contract.StateClosed, contract.StateMerged} {
		for name, ready := range map[string]bool{"draft": false, "ready": true} {
			t.Run("pull/"+state+" "+name, func(t *testing.T) {
				r, _ := open(t, Case{State: state, Ready: ready})
				got, err := r.Pull(t.Context(), Repo, Number)
				if want := (forge.Pull{Number: Number, Head: Commit, Base: Base, State: state, Draft: !ready}); err != nil || got != want {
					t.Errorf("pull request %+v, error %v, want %+v", got, err, want)
				}
			})
		}
	}
	for name, sent := range map[string][]forge.Status{"no entries": nil, "all entries": entries} {
		t.Run("statuses/"+name, func(t *testing.T) {
			r, _ := open(t, Case{Entries: sent})
			got, err := r.Statuses(t.Context(), Repo, Commit)
			if err != nil {
				t.Fatal(err)
			}
			// A caller finds a job by the ID of its entry, and 0 is no entry.
			seen := map[int64]bool{}
			for _, entry := range got {
				if entry.ID <= 0 || seen[entry.ID] {
					t.Errorf("ID %d of %q", entry.ID, entry.Name)
				}
				seen[entry.ID] = true
			}
			want := slices.Clone(sent)
			for i := range want {
				want[i].ID = int64(i) + 1
			}
			if !maps.Equal(newest(got), newest(want)) {
				t.Errorf("entries %v, want the newest of each name of %v", got, sent)
			}
		})
	}
	for name, sent := range map[string][]forge.Review{"no reviews": nil, "all kinds": reviews, "line comments": lines} {
		t.Run("reviews/"+name, func(t *testing.T) {
			r, _ := open(t, Case{Reviews: sent})
			got, err := r.Reviews(t.Context(), Repo, Number)
			if want := submitted(sent); err != nil || !slices.Equal(comparable(t, got), want) {
				t.Errorf("reviews %+v, error %v, want %+v", got, err, want)
			}
		})
	}
	t.Run("reviews/unknown state", func(t *testing.T) {
		r, s := open(t, Case{Reviews: append(slices.Clone(reviews), forge.Review{State: UnknownState, Commit: Commit})})
		got, err := r.Reviews(t.Context(), Repo, Number)
		if got != nil {
			t.Errorf("reviews %+v with an unknown one", got)
		}
		check(t, s, err, forge.ErrInvalid)
	})
	for name, sent := range map[string][]forge.Review{"reviews": reviews, "line comments": lines} {
		for _, fault := range []Fault{MissingPage, FailedPage, RepeatedPage, MovingTotal} {
			t.Run(name+"/"+fault.String(), func(t *testing.T) {
				r, s := open(t, Case{Fault: fault, Reviews: sent})
				if s.Whole {
					t.Skip("the fake cannot cut the reviews with this fault")
				}
				empty, err := reviewList(deadline(t), r)
				if !empty {
					t.Error("a shorter list, or a part of one with an error")
				}
				check(t, s, err, forge.ErrUnavailable, forge.ErrInvalid)
			})
		}
	}
}

// Every write of a Writer. The number is 0 for a write that gives none. label is
// the only label that the write can change, and has says if it is there after.
var writes = []struct {
	name   string
	number int64
	label  string
	has    bool
	run    func(context.Context, forge.Writer) (int64, error)
}{
	{"create pull request", Number, "", false, func(ctx context.Context, w forge.Writer) (int64, error) {
		return w.CreatePull(ctx, Repo, forge.NewPull{Head: Head, Base: Base, Title: Title, Body: Body})
	}},
	{"edit pull request", 0, "", false, func(ctx context.Context, w forge.Writer) (int64, error) {
		return 0, w.EditPull(ctx, Repo, Number, Title, Body)
	}},
	{"add label", 0, NewLabel, true, func(ctx context.Context, w forge.Writer) (int64, error) {
		return 0, w.AddLabel(ctx, Repo, Number, NewLabel)
	}},
	{"remove label", 0, OldLabel, false, func(ctx context.Context, w forge.Writer) (int64, error) {
		return 0, w.RemoveLabel(ctx, Repo, Number, OldLabel)
	}},
}

// others returns the labels of the pull request without name, in order.
func others(labels []string, name string) []string {
	labels = slices.DeleteFunc(slices.Clone(labels), func(l string) bool { return l == name })
	slices.Sort(labels)
	return labels
}

// TestWriter tests the writer that open makes for a fake.
func TestWriter(t *testing.T, open func(*testing.T, Case) (forge.Writer, Server)) {
	for _, op := range writes {
		faults := map[Fault]error{
			None: nil, Missing: forge.ErrNotFound, Denied: forge.ErrNotPermitted, Refused: forge.ErrRefused,
			ServerError: forge.ErrUnknown, LostRequest: forge.ErrUnknown, LostReply: forge.ErrUnknown,
			Redirect: forge.ErrUnknown, Ignored: forge.ErrUnknown, Unreadable: forge.ErrUnknown,
		}
		if op.label == "" { // a pull request write
			faults[TitleOnly], faults[BodyOnly] = forge.ErrUnknown, forge.ErrUnknown
		}
		for fault, want := range faults {
			t.Run(op.name+"/"+fault.String(), func(t *testing.T) {
				w, s := open(t, Case{Fault: fault, Redirect: elsewhere(t)})
				number, err := op.run(t.Context(), w)
				if want == nil {
					if err != nil || number != op.number {
						t.Errorf("number %d, error %v", number, err)
					}
				} else {
					check(t, s, err, want)
					// A lost write has no number. After another unknown result the
					// number of the forge can be there.
					known := want == forge.ErrUnknown && fault != LostRequest && fault != LostReply
					if number != 0 && (!known || number != op.number) {
						t.Errorf("number %d", number)
					}
					// A second class would make the result both definite and not.
					for _, class := range []error{forge.ErrNotFound, forge.ErrNotPermitted, forge.ErrUnavailable, forge.ErrInvalid, forge.ErrRefused, forge.ErrUnknown} {
						if errors.Is(err, class) != (class == want) {
							t.Errorf("classes of %v, want only %v", err, want)
						}
					}
				}
				if n := s.Writes(); n != 1 {
					t.Errorf("%d write requests", n)
				}
				got := s.Labels()
				if kept := others([]string{KeepLabel, OldLabel}, op.label); !slices.Equal(others(others(got, op.label), LateLabel), kept) {
					t.Errorf("labels %q, want %q to stay", got, kept)
				}
				if want == nil && op.label != "" && (slices.Contains(got, op.label) != op.has || !slices.Contains(got, LateLabel)) {
					t.Errorf("labels %q after the write", got)
				}
			})
		}
		t.Run(op.name+"/canceled", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			w, s := open(t, Case{Stall: func() { cancel(); <-release }})
			defer close(release)
			_, err := op.run(ctx, w)
			check(t, s, err, forge.ErrUnknown)
			check(t, s, err, context.Canceled)
			// Nothing is sent now, so the result is known.
			_, err = op.run(ctx, w)
			check(t, s, err, context.Canceled)
			if n := s.Writes(); errors.Is(err, forge.ErrUnknown) || n != 1 {
				t.Errorf("%v after %d write requests", err, n)
			}
		})
	}
	for name, run := range map[string]func(forge.Writer, context.Context, string, int64, string) error{
		"add label": forge.Writer.AddLabel, "remove label": forge.Writer.RemoveLabel,
	} {
		t.Run(name+"/missing label", func(t *testing.T) {
			const absent = "absent"
			w, s := open(t, Case{})
			err := run(w, t.Context(), Repo, Number, absent)
			var missing forge.MissingLabel
			if !errors.As(err, &missing) || missing.Name != absent || errors.Is(err, forge.ErrUnknown) {
				t.Errorf("error %v, want a missing label", err)
			}
			hidden(t, s, err)
			if n := s.Writes(); n != 0 {
				t.Errorf("%d write requests", n)
			}
		})
		t.Run(name+"/not a pull request", func(t *testing.T) {
			w, s := open(t, Case{})
			check(t, s, run(w, t.Context(), Repo, Number+1, KeepLabel), forge.ErrNotFound)
			if n := s.Writes(); n != 0 {
				t.Errorf("%d write requests", n)
			}
		})
	}
}

// elsewhere is an address on a second server, which must get no request.
func elsewhere(t *testing.T) string {
	var followed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	t.Cleanup(func() {
		server.Close()
		if followed.Load() {
			t.Error("a redirect was followed")
		}
	})
	return server.URL + "/" + Text
}

// check wants one of the errors, which hidden accepts.
func check(t *testing.T, s Server, err error, want ...error) {
	t.Helper()
	if !slices.ContainsFunc(want, func(w error) bool { return errors.Is(err, w) }) {
		t.Errorf("error %v, want %v", err, want)
	}
	hidden(t, s, err)
}

// hidden wants no token, address or server text in err.
func hidden(t *testing.T, s Server, err error) {
	t.Helper()
	if err == nil {
		return
	}
	u, parseErr := url.Parse(s.Address)
	if parseErr != nil || u.Hostname() == "" {
		t.Fatalf("bad address of the fake %q", s.Address)
	}
	for _, secret := range []string{ReadToken, WriteToken, Text, u.Hostname()} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error shows too much: %v", err)
		}
	}
}
