// Package forge is an in-memory pull request service for tests and examples.
// It has no network access and must not be imported by the production adapter.
//
// Like a real forge it checks that a write names the current head, and nothing
// else. It accepts duplicates and lets anyone release a hold. Matching, access
// and limits belong to the backend under test, so its mistakes stay visible.
package forge

import (
	"errors"
	"regexp"
	"slices"
	"sync"
)

var (
	ErrNotFound = errors.New("not found")
	ErrStale    = errors.New("head is not current")
	// ErrLost means the result did not arrive. The caller cannot tell whether
	// the change was applied.
	ErrLost = errors.New("result lost")
)

var fullID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Revision places a full commit ID on a branch and names the target branch.
type Revision struct {
	Repository, Branch, Head, Target string
}

// PullRequest follows its branch. Its comments, holds and runs keep the head
// they were requested for.
type PullRequest struct {
	Revision
	Number      int
	Title, Body string
	Comments    []Comment
	Holds       []Hold
	Runs        []Run
}

type Comment struct {
	ID                 int
	Author, Head, Body string
}

type Hold struct {
	ID          int
	Owner, Head string
}

// Run is one requested attempt of a kind such as "ci" or "review".
type Run struct {
	ID                    int
	Requester, Head, Kind string
	Active                bool
}

// Edit changes only the fields that are set.
type Edit struct {
	Title, Body *string
}

type branch struct{ repository, name string }

// Forge is empty and ready to use as a zero value.
type Forge struct {
	mu                     sync.Mutex
	heads                  map[branch]string
	pulls                  []PullRequest
	lastID, writes         int
	loseRequest, loseReply bool
}

// Push moves a branch and the pull requests that follow it.
func (f *Forge) Push(repository, name, head string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !fullID.MatchString(head) {
		return errors.New("head must be a full commit ID")
	}
	if f.heads == nil {
		f.heads = make(map[branch]string)
	}
	f.heads[branch{repository, name}] = head
	for i := range f.pulls {
		if p := &f.pulls[i]; p.Repository == repository && p.Branch == name {
			p.Head = head
		}
	}
	return nil
}

// LoseRequest makes the next valid write return ErrLost without applying it.
func (f *Forge) LoseRequest() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loseRequest = true
}

// LoseReply makes the next valid write return ErrLost after applying it.
func (f *Forge) LoseReply() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loseReply = true
}

// Writes counts applied writes, including those whose reply was lost.
func (f *Forge) Writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

// PullRequests returns an independent copy of the current state.
func (f *Forge) PullRequests() []PullRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.pulls)
	for i := range out {
		out[i] = out[i].clone()
	}
	return out
}

func (p PullRequest) clone() PullRequest {
	p.Comments = slices.Clone(p.Comments)
	p.Holds = slices.Clone(p.Holds)
	p.Runs = slices.Clone(p.Runs)
	return p
}

// Open always creates a pull request, even if an equal one exists.
func (f *Forge) Open(r Revision, title, body string) (PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	head, ok := f.heads[branch{r.Repository, r.Branch}]
	if !ok {
		return PullRequest{}, ErrNotFound
	}
	if r.Head != head {
		return PullRequest{}, ErrStale
	}
	p := PullRequest{Revision: r, Number: len(f.pulls) + 1, Title: title, Body: body}
	return send(f, p, func() { f.pulls = append(f.pulls, p) })
}

// Edit returns the whole pull request after the change.
func (f *Forge) Edit(number int, head string, e Edit) (PullRequest, error) {
	return write(f, number, head, func(p *PullRequest, _ int) (PullRequest, error) {
		if e.Title != nil {
			p.Title = *e.Title
		}
		if e.Body != nil {
			p.Body = *e.Body
		}
		return p.clone(), nil
	})
}

func (f *Forge) Comment(author string, number int, head, body string) (Comment, error) {
	return write(f, number, head, func(p *PullRequest, id int) (Comment, error) {
		c := Comment{ID: id, Author: author, Head: head, Body: body}
		p.Comments = append(p.Comments, c)
		return c, nil
	})
}

func (f *Forge) Hold(owner string, number int, head string) (Hold, error) {
	return write(f, number, head, func(p *PullRequest, id int) (Hold, error) {
		h := Hold{ID: id, Owner: owner, Head: head}
		p.Holds = append(p.Holds, h)
		return h, nil
	})
}

// Release removes a hold and returns it. A hold outlives the head it was
// placed on, so head is the current one.
func (f *Forge) Release(number int, head string, id int) (Hold, error) {
	return write(f, number, head, func(p *PullRequest, _ int) (Hold, error) {
		i := slices.IndexFunc(p.Holds, func(h Hold) bool { return h.ID == id })
		if i < 0 {
			return Hold{}, ErrNotFound
		}
		h := p.Holds[i]
		p.Holds = slices.Delete(p.Holds, i, i+1)
		return h, nil
	})
}

// Rerun starts another attempt. It stays active until Finish.
func (f *Forge) Rerun(requester string, number int, head, kind string) (Run, error) {
	return write(f, number, head, func(p *PullRequest, id int) (Run, error) {
		r := Run{ID: id, Requester: requester, Head: head, Kind: kind, Active: true}
		p.Runs = append(p.Runs, r)
		return r, nil
	})
}

// Finish ends a run as the forge itself would. It is not a client write.
func (f *Forge) Finish(id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pulls {
		for i := range p.Runs {
			if p.Runs[i].ID == id {
				p.Runs[i].Active = false
				return nil
			}
		}
	}
	return ErrNotFound
}

func write[T any](f *Forge, number int, head string, apply func(p *PullRequest, id int) (T, error)) (T, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var zero T
	if number < 1 || number > len(f.pulls) {
		return zero, ErrNotFound
	}
	if f.pulls[number-1].Head != head {
		return zero, ErrStale
	}
	p, id := f.pulls[number-1].clone(), f.lastID+1
	result, err := apply(&p, id)
	if err != nil {
		return zero, err
	}
	return send(f, result, func() { f.pulls[number-1], f.lastID = p, id })
}

// send applies a valid write and returns its result unless either is lost.
func send[T any](f *Forge, result T, commit func()) (T, error) {
	var zero T
	if f.loseRequest {
		f.loseRequest = false
		return zero, ErrLost
	}
	commit()
	f.writes++
	if f.loseReply {
		f.loseReply = false
		return zero, ErrLost
	}
	return result, nil
}
