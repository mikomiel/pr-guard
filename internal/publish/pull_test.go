package publish

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	fake "github.com/mikomiel/pr-guard/internal/sandbox/forge"
)

const (
	oldHead = "1111111111111111111111111111111111111111"
	newHead = "2222222222222222222222222222222222222222"
)

// pullForge puts the fake forge behind the interfaces. The fake has no states,
// so ended holds the head of each pull request that is not open.
type pullForge struct {
	forge.Reader
	forge.Writer
	t     *testing.T
	fake  *fake.Forge
	ended map[int64]string
	reads int
	// Faults.
	lag                         int // reads that show the old head
	readErr, createErr, editErr error
	afterCreate                 func()
	hide                        bool // the list stays empty
}

func newPullForge(t *testing.T) *pullForge {
	f := &pullForge{t: t, fake: &fake.Forge{}, ended: map[int64]string{}}
	f.push(newHead)
	old := pullWait
	pullWait = 0
	t.Cleanup(func() { pullWait = old })
	return f
}

func (f *pullForge) push(head string) {
	if err := f.fake.Push("o/r", "topic", head); err != nil {
		f.t.Fatal(err)
	}
}

// open adds a pull request as a person does.
func (f *pullForge) open(title, body string) int64 {
	rev := fake.Revision{Repository: "o/r", Branch: "topic", Head: newHead, Target: "main"}
	if pulls := f.fake.PullRequests(); len(pulls) > 0 {
		rev.Head = pulls[0].Head
	}
	p, err := f.fake.Open(rev, title, body)
	if err != nil {
		f.t.Fatal(err)
	}
	return int64(p.Number)
}

func (f *pullForge) Pulls(_ context.Context, repo, head, base string) ([]forge.Pull, error) {
	f.reads++
	if f.readErr != nil || f.hide {
		return nil, f.readErr
	}
	var out []forge.Pull
	for _, p := range f.fake.PullRequests() {
		if p.Repository != repo || p.Branch != head || p.Target != base {
			continue
		}
		pull := forge.Pull{Number: int64(p.Number), Head: p.Head, Base: base, State: contract.StateOpen, Title: p.Title, Body: p.Body}
		if end := f.ended[pull.Number]; end != "" {
			pull.Head, pull.State = end, contract.StateMerged
		} else if f.lag > 0 {
			f.lag--
			pull.Head = oldHead
		}
		out = append(out, pull)
	}
	return out, nil
}

func (f *pullForge) CreatePull(_ context.Context, repo string, p forge.NewPull) (int64, error) {
	// Only an unknown result can leave a pull request behind.
	if f.createErr != nil && !errors.Is(f.createErr, forge.ErrUnknown) {
		return 0, f.createErr
	}
	made, err := f.fake.Open(fake.Revision{Repository: repo, Branch: p.Head, Head: newHead, Target: p.Base}, p.Title, p.Body)
	if f.afterCreate != nil {
		f.afterCreate()
	}
	if errors.Is(err, fake.ErrLost) {
		return 0, forge.ErrUnknown
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return int64(made.Number), f.createErr
}

func (f *pullForge) EditPull(_ context.Context, _ string, number int64, title, body string) error {
	if f.editErr != nil {
		return f.editErr
	}
	change := fake.Edit{Title: &title, Body: &body}
	if title == "" { // As the forge: the title stays.
		change.Title = nil
	}
	_, err := f.fake.Edit(int(number), newHead, change)
	return err
}

func wanted() PullWant {
	return PullWant{Repository: "o/r", Branch: "topic", Target: "main", Commit: newHead, Head: newHead, Title: "T", Body: "B"}
}

// run also checks the number of pull requests on the forge after the call.
func (f *pullForge) run(want PullWant, result PullResult, pulls int, fail error) {
	f.t.Helper()
	got, err := OpenPull(f.t.Context(), f, f, want)
	if got != result || !errors.Is(err, fail) {
		f.t.Errorf("%+v, %v, want %+v, %v", got, err, result, fail)
	}
	if n := len(f.fake.PullRequests()); n != pulls {
		f.t.Errorf("%d pull requests, want %d", n, pulls)
	}
}

func TestOpenPull(t *testing.T) {
	opened := PullResult{Outcome: PullOpen, Number: 1, Created: 1}
	found := PullResult{Outcome: PullOpen, Number: 1}
	t.Run("creates once", func(t *testing.T) {
		f := newPullForge(t)
		f.run(wanted(), opened, 1, nil)
		f.run(wanted(), found, 1, nil)
		if p := f.fake.PullRequests()[0]; p.Title != "T" || p.Body != "B" || p.Target != "main" {
			t.Errorf("%+v", p)
		}
	})
	t.Run("keeps the texts of a person when the head moves", func(t *testing.T) {
		f := newPullForge(t)
		f.push(oldHead)
		if _, err := f.fake.Open(fake.Revision{Repository: "o/r", Branch: "topic", Head: oldHead, Target: "main"}, "Edited", ""); err != nil {
			t.Fatal(err)
		}
		f.push(newHead)
		f.run(wanted(), found, 1, nil)
		if p := f.fake.PullRequests()[0]; p.Title != "Edited" || p.Body != "" || f.fake.Writes() != 1 {
			t.Errorf("%+v", p)
		}
	})
	t.Run("waits for the head", func(t *testing.T) {
		f := newPullForge(t)
		f.open("T", "B")
		f.lag = pullReads - 1
		f.run(wanted(), found, 1, nil)
		f.lag, f.reads = pullReads, 0
		f.run(wanted(), PullResult{}, 1, errNotSeen)
		if f.reads != pullReads {
			t.Errorf("%d reads", f.reads)
		}
	})
	t.Run("stops with ctx", func(t *testing.T) {
		f := newPullForge(t)
		f.open("T", "B")
		f.lag, pullWait = 1, 1<<62
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, err := OpenPull(ctx, f, f, wanted()); got != (PullResult{}) || !errors.Is(err, context.Canceled) {
			t.Errorf("%+v, %v", got, err)
		}
	})
	t.Run("two are open", func(t *testing.T) {
		f := newPullForge(t)
		f.open("T", "B")
		f.open("T", "B")
		f.run(wanted(), PullResult{Outcome: PullAmbiguous}, 2, nil)
	})
	t.Run("closed with the recorded commit", func(t *testing.T) {
		f := newPullForge(t)
		f.ended[f.open("T", "B")] = newHead
		f.run(wanted(), PullResult{Outcome: PullClosed}, 1, nil)
		f.open("T", "B") // Also with an open one.
		f.run(wanted(), PullResult{Outcome: PullClosed}, 2, nil)
		later := wanted()
		later.Head = oldHead // The branch has newer commits.
		f.run(later, PullResult{Outcome: PullClosed}, 2, nil)
	})
	t.Run("closed with the tip of the branch", func(t *testing.T) {
		f := newPullForge(t)
		f.ended[f.open("T", "B")] = newHead
		want := wanted()
		want.Commit = oldHead
		f.run(want, PullResult{Outcome: PullClosed}, 1, nil)
	})
	t.Run("closed right after the create", func(t *testing.T) {
		f := newPullForge(t)
		f.afterCreate = func() { f.ended[1] = oldHead }
		f.run(wanted(), PullResult{Outcome: PullClosed, Created: 1}, 1, nil)
	})
	t.Run("closed with another commit", func(t *testing.T) {
		f := newPullForge(t)
		f.ended[f.open("T", "B")] = oldHead
		f.run(wanted(), PullResult{Outcome: PullClosed}, 1, nil)
		// If a person opened another pull request on the branch, use it.
		f.open("T", "B")
		f.run(wanted(), PullResult{Outcome: PullOpen, Number: 2}, 2, nil)
	})
	t.Run("the target has the commit", func(t *testing.T) {
		f := newPullForge(t)
		want := wanted()
		want.InTarget = true
		f.run(want, PullResult{Outcome: PullInTarget}, 0, nil)
	})
	t.Run("lost reply", func(t *testing.T) {
		f := newPullForge(t)
		f.fake.LoseReply()
		f.run(wanted(), found, 1, nil)
		f.run(wanted(), found, 1, nil)
	})
	t.Run("lost request", func(t *testing.T) {
		f := newPullForge(t)
		f.fake.LoseRequest()
		f.run(wanted(), PullResult{}, 0, forge.ErrUnknown)
		if f.reads != 2 {
			t.Errorf("%d reads", f.reads)
		}
		f.run(wanted(), opened, 1, nil)
	})
	t.Run("the list is late after a create", func(t *testing.T) {
		f := newPullForge(t)
		f.afterCreate = func() { f.hide = true }
		f.run(wanted(), PullResult{Created: 1}, 1, errNotSeen)
	})
	t.Run("an unknown create and a late list", func(t *testing.T) {
		f := newPullForge(t)
		f.createErr, f.afterCreate = forge.ErrUnknown, func() { f.hide = true }
		f.run(wanted(), PullResult{Created: 1}, 1, forge.ErrUnknown)
	})
	t.Run("refused create", func(t *testing.T) {
		f := newPullForge(t)
		f.createErr = forge.ErrRefused
		f.run(wanted(), PullResult{}, 0, forge.ErrRefused)
	})
	t.Run("incomplete list", func(t *testing.T) {
		f := newPullForge(t)
		f.readErr = forge.ErrUnavailable
		f.run(wanted(), PullResult{}, 0, forge.ErrUnavailable)
	})
	t.Run("bad input", func(t *testing.T) {
		f := newPullForge(t)
		for _, change := range []func(*PullWant){
			func(w *PullWant) { w.Branch = "" },
			func(w *PullWant) { w.Target = "" },
			func(w *PullWant) { w.Target = "Topic" },
			func(w *PullWant) { w.Commit = "" },
			func(w *PullWant) { w.Head = strings.Repeat("g", 40) },
		} {
			want := wanted()
			change(&want)
			f.run(want, PullResult{}, 0, errPull)
		}
		if f.reads != 0 {
			t.Errorf("%d reads", f.reads)
		}
	})
}

func TestOpenPullDescription(t *testing.T) {
	// edit is what happens to the pull request before the create call returns.
	edit := func(f *pullForge, change fake.Edit) {
		f.afterCreate = func() {
			if _, err := f.fake.Edit(1, newHead, change); err != nil {
				t.Fatal(err)
			}
		}
	}
	empty, other, mine := "", "Other", "Mine"
	for _, test := range []struct {
		name        string
		change      fake.Edit
		title, body string
	}{
		{"left empty", fake.Edit{Body: &empty}, "T", "B"},
		{"a person changed the title", fake.Edit{Title: &other, Body: &empty}, "Other", ""},
		{"it has a text", fake.Edit{Body: &mine}, "T", "Mine"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPullForge(t)
			f.createErr = forge.ErrUnknown
			edit(f, test.change)
			f.run(wanted(), PullResult{Outcome: PullOpen, Number: 1, Created: 1}, 1, nil)
			if p := f.fake.PullRequests()[0]; p.Body != test.body || p.Title != test.title {
				t.Errorf("%+v", p)
			}
		})
	}
	// Without a number, nothing proves that the pull request is the new one.
	f := newPullForge(t)
	f.fake.LoseReply()
	edit(f, fake.Edit{Body: &empty})
	f.run(wanted(), PullResult{Outcome: PullOpen, Number: 1}, 1, nil)
	if body := f.fake.PullRequests()[0].Body; body != "" {
		t.Errorf("body %q", body)
	}
	f = newPullForge(t)
	f.createErr, f.editErr = forge.ErrUnknown, forge.ErrUnknown
	edit(f, fake.Edit{Body: &empty})
	f.run(wanted(), PullResult{Created: 1}, 1, forge.ErrUnknown)
	// A person empties it right after a confirmed create.
	f = newPullForge(t)
	f.afterCreate = func() {
		empty := ""
		if _, err := f.fake.Edit(1, newHead, fake.Edit{Body: &empty}); err != nil {
			t.Fatal(err)
		}
	}
	f.run(wanted(), PullResult{Outcome: PullOpen, Number: 1, Created: 1}, 1, nil)
	if body := f.fake.PullRequests()[0].Body; body != "" {
		t.Errorf("body %q", body)
	}
	// The same, when the list shows it late.
	f = newPullForge(t)
	f.afterCreate = func() { f.hide = true }
	f.run(wanted(), PullResult{Created: 1}, 1, errNotSeen)
	if _, err := f.fake.Edit(1, newHead, fake.Edit{Body: &empty}); err != nil {
		t.Fatal(err)
	}
	f.hide = false
	f.run(wanted(), PullResult{Outcome: PullOpen, Number: 1}, 1, nil)
	if body := f.fake.PullRequests()[0].Body; body != "" {
		t.Errorf("body %q", body)
	}
}
