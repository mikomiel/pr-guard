package workspace

import (
	"os"

	"github.com/mikomiel/pr-guard/internal/store"
)

// Publication is one publish on a workspace. It holds the lock of the record
// until Close, so no other write runs.
type Publication struct {
	View    *View
	records *store.Dir
	turn    *turn
}

// BeginPublication checks what every write checks, in the order of the contract.
// An unfinished publication does not stop it, any other unfinished write does.
func BeginPublication(stateDir, workspaceDir, principal, label, handle string) (*Publication, error) {
	return BeginPublicationIn(stateDir, Roots{Default: workspaceDir}, principal, label, handle)
}

// BeginPublicationIn is like BeginPublication using per-repository workspace roots.
func BeginPublicationIn(stateDir string, roots Roots, principal, label, handle string) (*Publication, error) {
	return begunIn(stateDir, roots, principal, label, handle, false)
}

// BeginRefresh is BeginPublication for a refresh, which also finishes an
// interrupted merge.
func BeginRefresh(stateDir, workspaceDir, principal, label, handle string) (*Publication, error) {
	return BeginRefreshIn(stateDir, Roots{Default: workspaceDir}, principal, label, handle)
}

// BeginRefreshIn is like BeginRefresh using per-repository workspace roots.
func BeginRefreshIn(stateDir string, roots Roots, principal, label, handle string) (*Publication, error) {
	return begunIn(stateDir, roots, principal, label, handle, true)
}

func begunIn(stateDir string, roots Roots, principal, label, handle string, refresh bool) (_ *Publication, err error) {
	restrictUmask()
	records, err := store.Open(stateDir, recordKind)
	if err != nil {
		return nil, unavailable(err)
	}
	p := &Publication{records: records}
	defer func() {
		if err != nil {
			p.Close()
		}
	}()
	if p.turn, err = beginWrite(records, principal, label, handle); err != nil {
		return nil, err
	}
	entry := p.turn.entry
	dir := roots.Dir(entry.Repository)
	if dir == "" && roots.Any() {
		return nil, unavailable(errWorkspaceDir)
	}
	work, err := openWorkspaceRoot(dir)
	if err != nil {
		return nil, err
	}
	if work != nil {
		work.Close()
	}
	if entry.Inode == 0 || entry.Removal != nil || entry.Unresolved && entry.Publication == nil || entry.Merge != nil && !refresh {
		return nil, entry.pending()
	}
	p.View = newView(stateDir, dir, principal, handle, entry)
	return p, nil
}

// BeginForgeWrite is BeginPublication for one write to the forge that has no
// record, such as a hold. Every unfinished write stops it, also a publication.
// The caller uses View, Accept, Lock and Close.
func BeginForgeWrite(stateDir, workspaceDir, principal, label, handle string) (*Publication, error) {
	return BeginForgeWriteIn(stateDir, Roots{Default: workspaceDir}, principal, label, handle)
}

// BeginForgeWriteIn is like BeginForgeWrite using per-repository workspace roots.
func BeginForgeWriteIn(stateDir string, roots Roots, principal, label, handle string) (*Publication, error) {
	p, err := BeginPublicationIn(stateDir, roots, principal, label, handle)
	if err == nil && p.turn.entry.unresolved() {
		p.Close()
		return nil, p.turn.entry.pending()
	}
	return p, err
}

// Record returns the record of the last publication, or nil, and whether its end
// is unconfirmed.
func (p *Publication) Record() (*Pending, bool) {
	return p.turn.entry.Publication, p.turn.entry.Unresolved
}

// Store writes the record. It does not renew the lease: the request can still be
// refused. After an error it is unknown which record is on disk.
func (p *Publication) Store(record *Pending, unresolved bool) error {
	p.turn.entry.Publication, p.turn.entry.Unresolved = record, unresolved
	if p.turn.lock.Write(recordVersion, p.turn.entry) != nil {
		return ErrUncertain
	}
	return nil
}

// PullRequest is the number of the pull request that Pull kept, or 0.
func (p *Publication) PullRequest() int64 { return p.turn.entry.PullRequest }

// Pull keeps the pull request of a publication and its head, which lanes then
// reports. The next Store or Accept writes them.
func (p *Publication) Pull(number int64, head string) {
	p.turn.entry.PullRequest, p.turn.entry.Head = number, head
}

// BranchCreated keeps that a push of this publication created the remote branch.
// The next Store or Accept writes it.
func (p *Publication) BranchCreated() { p.turn.entry.BranchCreated = true }

// Accept renews the lease, after a request that passed all checks.
func (p *Publication) Accept() error { return p.turn.accept() }

// Lock is the lock file of the record. A program that must not outlive the lock
// holds it open.
func (p *Publication) Lock() *os.File { return p.turn.lock.File() }

// Close releases the lock.
func (p *Publication) Close() {
	if p.turn != nil {
		p.turn.lock.Close()
	}
	p.records.Close()
}
