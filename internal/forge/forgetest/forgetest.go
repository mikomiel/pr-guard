// Package forgetest has the tests that every driver of a forge passes. A driver
// gives a fake server of its forge. A driver that only reads calls only
// TestReader. Only test files import this package.
//
// The fakes do not check all of a request. A driver also tests the exact request
// of each write.
package forgetest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	// The driver under test uses these tokens.
	ReadToken  = "synthetic-marker"
	WriteToken = "synthetic-write-marker"
	// Text is in every error answer of a fake, as the words of the server.
	Text = "synthetic-server-text"

	// A fake holds one pull request: open, a draft, from Head into Base, with
	// the commit Commit and another title and description than Title and Body.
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
	NoData       // answers success with JSON null for the data
	MissingPage  // the pages after the first are empty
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
	// Entries of Commit, the oldest first, without IDs. The fake gives IDs that
	// grow, and at most two entries in a page. The name of an entry is unique
	// only together with its ID.
	Entries  []forge.Status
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
}

var entries = []forge.Status{
	{Name: "unit", Conclusion: contract.ConclusionSuccess},
	{Name: "lint", Conclusion: contract.ConclusionPending},
	{Name: "unit", Conclusion: contract.ConclusionFailure},
	{Name: "docs", Conclusion: contract.ConclusionCanceled},
	{Name: "scan", Conclusion: contract.ConclusionSkipped},
	{Name: "lint", Conclusion: contract.ConclusionSuccess},
}

// TestReader tests the reader that open makes for a fake.
func TestReader(t *testing.T, open func(*testing.T, Case) (forge.Reader, Server)) {
	pull := func(ctx context.Context, r forge.Reader) (bool, error) {
		got, err := r.Pull(ctx, Repo, Number)
		if want := (forge.Pull{Number: Number, Head: Commit, Base: Base, State: contract.StateOpen, Draft: true}); err == nil && got != want {
			t.Errorf("pull request %+v, want %+v", got, want)
		}
		return got == forge.Pull{}, err
	}
	statuses := func(ctx context.Context, r forge.Reader) (bool, error) {
		got, err := r.Statuses(ctx, Repo, Commit)
		return got == nil, err
	}
	// A failed read gives no part of an answer.
	fails := func(t *testing.T, fault Fault, read func(context.Context, forge.Reader) (bool, error), want ...error) {
		t.Helper()
		redirect := elsewhere(t)
		r, s := open(t, Case{Fault: fault, Entries: entries, Redirect: redirect})
		empty, err := read(t.Context(), r)
		if !empty {
			t.Error("a part of an answer with an error")
		}
		check(t, s, err, want...)
		if errors.Is(err, forge.ErrNotFound) != (fault == Missing) {
			t.Errorf("not found: %v", err)
		}
	}

	for name, read := range map[string]func(context.Context, forge.Reader) (bool, error){"pull": pull, "statuses": statuses} {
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
	t.Run("pull", func(t *testing.T) {
		r, _ := open(t, Case{})
		if _, err := pull(t.Context(), r); err != nil {
			t.Error(err)
		}
	})
	for name, want := range map[string][]forge.Status{"no entries": nil, "all entries": entries} {
		t.Run("statuses/"+name, func(t *testing.T) {
			r, _ := open(t, Case{Entries: want})
			got, err := r.Statuses(t.Context(), Repo, Commit)
			if err != nil || got == nil {
				t.Fatalf("entries %v, error %v", got, err)
			}
			last := map[string]int64{}
			for i := range got {
				if got[i].ID <= last[got[i].Name] {
					t.Errorf("ID %d of %q is not larger than %d", got[i].ID, got[i].Name, last[got[i].Name])
				}
				last[got[i].Name], got[i].ID = got[i].ID, 0
			}
			if !slices.Equal(got, want) {
				t.Errorf("entries %v, want %v", got, want)
			}
		})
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
