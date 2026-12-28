package workspace

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/store"
)

// Why a request for a workspace was refused. store.ErrBusy says that a write
// runs. Only after ErrUncertain can the request have had an effect.
var (
	ErrUnknown   = errors.New("no workspace has this handle")
	ErrHeld      = errors.New("another connection holds the workspace")
	ErrUncertain = errors.New("the lease of the workspace is unconfirmed")
	// ErrNoDirectory is also the answer after a prepare without a confirmed end.
	ErrNoDirectory = errors.New("the workspace has no complete directory")
	ErrNotHolder   = errors.New("the connection does not hold the workspace")
	ErrPending     = errors.New("an earlier write to the workspace is unresolved")
	// ErrResolving is the ErrPending of a merge with conflicts that is held. Only a
	// resolve ends it.
	ErrResolving = fmt.Errorf("%w: a merge with conflicts is held", ErrPending)
	// ErrHeldMerge keeps a program of the operator out: it can commit or change
	// the index, and then abort cannot bring back what was there.
	ErrHeldMerge = errors.New("the workspace holds an unfinished merge, which a program could make impossible " +
		"to abort; end it with resolve first")

	errDamaged = errors.New("a record of a workspace is damaged")
)

// load returns a record only if it has what each user of it needs.
func load(records *store.Dir, handle string) (record, error) {
	var entry record
	if err := records.Read(handle, recordVersion, &entry); err != nil {
		return record{}, err
	}
	if !contract.IsAlias(entry.Principal) || !contract.IsAlias(entry.Repository) || !contract.IsCommit(entry.Base) || entry.Created.IsZero() {
		return record{}, errDamaged
	}
	if r := entry.Removal; r != nil && (!entry.Unresolved || entry.Inode == 0 || r.Cleanup && r.Unfinished) {
		return record{}, errDamaged
	}
	for p := entry.Publication; p != nil; p = p.Previous {
		if p.Request.Snapshot == "" || p.Request.ExpectedTip == "" || (p.Commit != "" || p.Parent != "") && !(contract.IsCommit(p.Commit) && contract.IsCommit(p.Parent)) {
			return record{}, errDamaged
		}
	}
	if (entry.PullRequest != 0 || entry.Head != "") && (entry.PullRequest < 1 || !contract.IsCommit(entry.Head)) {
		return record{}, errDamaged
	}
	if entry.Merge != nil && !entry.Merge.valid() ||
		entry.Refreshed != "" && !contract.IsCommit(entry.Refreshed) || entry.Unpushed != "" && !contract.IsCommit(entry.Unpushed) {
		return record{}, errDamaged
	}
	return entry, nil
}

// commits returns each commit that the record can be the last to name, or empty
// strings. Base is of the target branch, and Merge stops a removal.
func (r record) commits() []string {
	all := []string{r.Unpushed, r.Refreshed, r.Head}
	for p := r.Publication; p != nil; p = p.Previous {
		all = append(all, p.Commit) // Parent is below it.
	}
	return all
}

// unresolved reports whether an earlier write has no confirmed end.
func (r record) unresolved() bool { return r.Unresolved || r.Merge != nil || r.Unpushed != "" }

// holds reports whether a merge with conflicts waits for a resolve. While it
// moves to a new target tip, it waits for a refresh.
func (r record) holds() bool { return r.Merge.Waiting() && r.Merge.Next == nil }

// pending is the error of a write that an unfinished one stops.
func (r record) pending() error {
	if r.holds() {
		return ErrResolving
	}
	return ErrPending
}

func openExistingRecords(stateDir string) (*store.Dir, bool, error) {
	records, err := store.OpenExisting(stateDir, recordKind)
	if !errors.Is(err, fs.ErrNotExist) {
		return records, false, err
	}
	root, rerr := store.OpenExistingRoot(stateDir)
	if rerr == nil {
		root.Close()
		return nil, true, nil
	}
	if !errors.Is(rerr, fs.ErrNotExist) {
		return nil, false, rerr
	}
	records, err = store.Open(stateDir, recordKind)
	return records, false, err
}

// OfPull returns a workspace of the principal for this pull request, or "", and
// whether it holds a merge with conflicts. One that does comes first, and one
// that is being removed does not count. It takes no lock, and a record that it
// cannot read says nothing: the workspace can be one of another pull request.
func OfPull(stateDir, principal, repository string, number int64) (found string, holds bool) {
	records, err := store.OpenExisting(stateDir, recordKind)
	if err != nil {
		return "", false
	}
	defer records.Close()
	names, _ := records.Names()
	for _, handle := range names {
		entry, err := owned(records, principal, handle)
		switch {
		case err != nil || entry.Repository != repository || entry.PullRequest != number:
		case entry.Merge.Waiting():
			return handle, true
		case entry.Removal == nil:
			found = handle
		}
	}
	return found, false
}

// owned is load for one principal. It does not tell a foreign workspace from none.
func owned(records *store.Dir, principal, handle string) (record, error) {
	if !contract.IsAlias(handle) {
		return record{}, ErrUnknown
	}
	entry, err := load(records, handle)
	switch {
	case errors.Is(err, fs.ErrNotExist) || err == nil && entry.Principal != principal:
		return record{}, ErrUnknown
	case err != nil:
		return record{}, unavailable(err)
	}
	return entry, nil
}

// Repository returns the alias of the repository of a workspace of the principal.
func Repository(stateDir, principal, handle string) (string, error) {
	records, empty, err := openExistingRecords(stateDir)
	if err != nil {
		return "", unavailable(err)
	}
	if empty {
		return "", ErrUnknown
	}
	defer records.Close()
	entry, err := owned(records, principal, handle)
	return entry.Repository, err
}

// unavailableRecord names the record, so that the operator can find it.
func unavailableRecord(handle string, cause error) error {
	return unavailable(fmt.Errorf("record %s: %w", handle, cause))
}

// cut shortens a lease that a clock change made longer than a lease can be.
func (r *record) cut(now time.Time) bool {
	limit := now.Add(leaseTime)
	if !r.LeaseEnd.After(limit) {
		return false
	}
	r.LeaseEnd = limit.UTC()
	return true
}

// A claim or a listing holds the lock of a record for a moment, a write for
// longer. So a lock is busy only if it stays held this long.
const (
	lockWait  = 100 * time.Millisecond
	lockRetry = 5 * time.Millisecond
)

func lockShortly(records *store.Dir, handle string) (*store.Lock, error) {
	end := time.Now().Add(lockWait)
	for {
		lock, err := records.Lock(handle)
		if !errors.Is(err, store.ErrBusy) || time.Now().After(end) {
			return lock, err
		}
		time.Sleep(lockRetry)
	}
}

// turn is one request on one workspace, under the lock of its record.
type turn struct {
	lock  *store.Lock
	entry record
}

// begin starts a request that can change a workspace. The caller closes the
// lock, and calls accept first if the request passed all its checks. A write
// must check before that its label is the holder, and entry.Unresolved.
func begin(records *store.Dir, principal, label, handle string) (*turn, error) {
	if label == "" || !contract.IsAlias(principal) {
		return nil, ErrUnavailable
	}
	lock, err := lockOwned(records, principal, handle)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	entry, err := owned(records, principal, handle)
	if err == nil && entry.cut(now) {
		if failed := lock.Write(recordVersion, entry); failed != nil {
			err = unavailable(failed)
		}
	}
	if err == nil && entry.Holder != label && entry.Holder != "" && entry.LeaseEnd.After(now) {
		err = ErrHeld
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	return &turn{lock, entry}, nil
}

// beginWrite is begin for a write, which only the holder can make.
func beginWrite(records *store.Dir, principal, label, handle string) (*turn, error) {
	t, err := begin(records, principal, label, handle)
	switch {
	case errors.Is(err, ErrHeld):
		return nil, ErrNotHolder
	case err != nil:
		return nil, err
	case t.entry.Holder != label:
		t.lock.Close()
		return nil, ErrNotHolder
	}
	return t, nil
}

// lockOwned takes the lock of a workspace of the principal. The record can
// change until then, so the caller reads it again under the lock.
func lockOwned(records *store.Dir, principal, handle string) (*store.Lock, error) {
	// Before the lock, which would make a file for any handle of a client.
	if _, err := owned(records, principal, handle); err != nil {
		return nil, err
	}
	lock, err := lockShortly(records, handle)
	switch {
	case errors.Is(err, store.ErrBusy):
		return nil, store.ErrBusy
	case err != nil:
		return nil, unavailable(err)
	}
	return lock, nil
}

// openWorkspaceRoot validates workspaceDir without creating it if it is absent.
func openWorkspaceRoot(workspaceDir string) (*os.Root, error) {
	if workspaceDir == "" {
		return nil, nil
	}
	work, err := store.OpenExistingRoot(workspaceDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, unavailable(errWorkspaceDir)
	}
	return work, nil
}

// Occupy takes the lock of a workspace for a program of the operator and returns
// its directory. The holder and the lease do not matter, and no record changes.
// While the lock is held, a claim and each write get store.ErrBusy. The caller
// passes Lock.File to the program and closes the lock.
func Occupy(stateDir, workspaceDir, principal, handle string) (*store.Lock, string, error) {
	return OccupyIn(stateDir, Roots{Default: workspaceDir}, principal, handle)
}

// OccupyIn is like Occupy using per-repository workspace roots.
func OccupyIn(stateDir string, roots Roots, principal, handle string) (*store.Lock, string, error) {
	records, err := store.Open(stateDir, recordKind)
	if err != nil {
		return nil, "", unavailable(err)
	}
	defer records.Close()
	lock, err := lockOwned(records, principal, handle)
	if err != nil {
		return nil, "", err
	}
	path := ""
	entry, err := owned(records, principal, handle)
	if err == nil {
		dir := roots.Dir(entry.Repository)
		if dir == "" && roots.Any() {
			lock.Close()
			return nil, "", unavailable(errWorkspaceDir)
		}
		work, werr := openWorkspaceRoot(dir)
		if werr != nil {
			lock.Close()
			return nil, "", werr
		}
		if work != nil {
			defer work.Close()
		}
		switch {
		case entry.Merge != nil && entry.Merge.Conflicts != nil:
			err = ErrHeldMerge
		case entry.Merge != nil:
			err = ErrMerging
		case entry.Removal != nil:
			err = ErrUnprepared
		default:
			if path = locationRoot(work, dir, handle, entry); path == "" {
				err = ErrNoDirectory
			}
		}
	}
	if err != nil {
		lock.Close()
		return nil, "", err
	}
	return lock, path, nil
}

// accept renews the lease of the holder and writes the record.
func (t *turn) accept() error {
	t.entry.LeaseEnd = time.Now().Add(leaseTime).UTC()
	if t.lock.Write(recordVersion, t.entry) != nil {
		return ErrUncertain
	}
	return nil
}

// Claim makes the connection label the holder of a workspace. It changes only
// the record.
func Claim(stateDir, principal, label, handle string) (contract.Claimed, error) {
	var none contract.Claimed
	records, err := store.Open(stateDir, recordKind)
	if err != nil {
		return none, unavailable(err)
	}
	defer records.Close()
	t, err := begin(records, principal, label, handle)
	if err != nil {
		return none, err
	}
	defer t.lock.Close()
	t.entry.TakenOver = t.entry.TakenOver || t.entry.Holder != label
	t.entry.Holder = label
	if err := t.accept(); err != nil {
		return none, err
	}
	return contract.Claimed{
		Workspace:    contract.Workspace{Repository: t.entry.Repository, Base: t.entry.Base, Handle: handle},
		LeaseSeconds: int64(leaseTime / time.Second), Unresolved: t.entry.unresolved(), TakenOver: t.entry.TakenOver,
	}, nil
}

// Lanes returns every workspace of the principal, or an error and none. label
// is empty for a caller without a connection.
func Lanes(stateDir, workspaceDir, principal, label string) ([]contract.Lane, error) {
	return LanesIn(stateDir, Roots{Default: workspaceDir}, principal, label)
}

// LanesIn is like Lanes using per-repository workspace roots.
func LanesIn(stateDir string, roots Roots, principal, label string) ([]contract.Lane, error) {
	opened := map[string]*os.Root{}
	defer func() {
		for _, work := range opened {
			if work != nil {
				work.Close()
			}
		}
	}()
	for _, dir := range roots.uniqueDirs() {
		work, err := openWorkspaceRoot(dir)
		if err != nil {
			return nil, err
		}
		opened[dir] = work
	}
	records, empty, err := openExistingRecords(stateDir)
	if err != nil {
		return nil, unavailable(err)
	}
	if empty {
		return nil, nil
	}
	defer records.Close()
	names, err := records.Names()
	if err != nil {
		return nil, unavailable(err)
	}
	var lanes []contract.Lane
	for _, handle := range names {
		entry, err := load(records, handle)
		// Never lock or write the record of another principal.
		if err == nil && entry.Principal == principal {
			entry, err = current(records, handle, entry)
		}
		switch {
		case errors.Is(err, fs.ErrNotExist): // Removed since Names.
			continue
		case err != nil: // It can be one of this principal.
			return nil, unavailableRecord(handle, err)
		case entry.Principal != principal:
			continue
		}
		holder := contract.HolderNone
		switch {
		case label != "" && entry.Holder == label: // Also after the lease, until another claim.
			holder = contract.HolderSelf
		case entry.Holder != "" && entry.LeaseEnd.After(time.Now()):
			holder = contract.HolderOther
		}
		dir := roots.Dir(entry.Repository)
		lanes = append(lanes, contract.Lane{Handle: handle, Repository: entry.Repository, Base: entry.Base,
			CreatedAt: entry.Created.UTC().Format(time.RFC3339), Holder: holder, Unresolved: entry.unresolved(),
			Path: locationRoot(opened[dir], dir, handle, entry), PullRequest: entry.PullRequest, Head: entry.Head})
	}
	return lanes, nil
}

// current brings a loaded record up to date for a listing. It saves a lease that
// had to be cut, and a write that still runs is not reported as unresolved.
func current(records *store.Dir, handle string, entry record) (record, error) {
	if !entry.unresolved() && !entry.cut(time.Now()) {
		return entry, nil
	}
	lock, err := lockShortly(records, handle)
	if errors.Is(err, store.ErrBusy) {
		entry.Unresolved, entry.Merge, entry.Unpushed = false, nil, ""
		return entry, nil
	}
	if err != nil {
		return record{}, err
	}
	defer lock.Close()
	if entry, err = load(records, handle); err == nil && entry.cut(time.Now()) {
		err = lock.Write(recordVersion, entry)
	}
	return entry, err
}

// location returns the directory of a workspace only if it is still the
// worktree that was made.
func location(workspaceDir, handle string, entry record) string {
	work, err := openWorkspaceRoot(workspaceDir)
	if err != nil || work == nil {
		return ""
	}
	defer work.Close()
	return locationRoot(work, workspaceDir, handle, entry)
}

// locationRoot verifies name inside work and returns its absolute path only if
// it is still the worktree that was made.
func locationRoot(work *os.Root, workspaceDir, name string, entry record) string {
	// An unfinished publication does not change which directory it is.
	if work == nil || workspaceDir == "" || entry.Unresolved && entry.Publication == nil || entry.Link == "" || entry.Inode == 0 {
		return ""
	}
	if info, err := work.Lstat(name); err != nil || !info.IsDir() || inode(info) != entry.Inode {
		return ""
	}
	dir, err := work.OpenRoot(name)
	if err != nil {
		return ""
	}
	defer dir.Close()
	if info, err := dir.Stat("."); err != nil || !info.IsDir() || inode(info) != entry.Inode {
		return ""
	}
	finfo, err := dir.Lstat(".git")
	// The size bounds the read: the agent can write any file here.
	if err != nil || !finfo.Mode().IsRegular() || finfo.Size() != int64(len(entry.Link)) {
		return ""
	}
	// Without O_NONBLOCK, a FIFO that replaced .git would block.
	f, err := dir.OpenFile(".git", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if now, err := f.Stat(); err != nil || !now.Mode().IsRegular() || !os.SameFile(finfo, now) || now.Size() != int64(len(entry.Link)) {
		return ""
	}
	if content, err := io.ReadAll(io.LimitReader(f, int64(len(entry.Link))+1)); err != nil || string(content) != entry.Link {
		return ""
	}
	return filepath.Join(workspaceDir, name)
}

// Release removes the label as the holder of every workspace of the principal,
// except where a write runs. For all records it waits lockWait at most.
func Release(stateDir, principal, label string) error {
	if label == "" || !contract.IsAlias(principal) {
		return ErrUnavailable
	}
	records, err := store.Open(stateDir, recordKind)
	if err != nil {
		return unavailable(err)
	}
	defer records.Close()
	names, err := records.Names()
	if err != nil {
		return unavailable(err)
	}
	// One that fails does not keep the others held.
	var failed error
	var end time.Time
	for {
		var busy []string
		for _, handle := range names {
			switch err := release(records, principal, label, handle); {
			case errors.Is(err, store.ErrBusy):
				busy = append(busy, handle)
			case err != nil:
				failed = unavailableRecord(handle, err)
			}
		}
		if end.IsZero() {
			end = time.Now().Add(lockWait)
		}
		if len(busy) == 0 || time.Now().After(end) {
			return failed
		}
		names = busy
		time.Sleep(lockRetry)
	}
}

func release(records *store.Dir, principal, label, handle string) error {
	mine := func() (record, bool, error) {
		entry, err := load(records, handle)
		if errors.Is(err, fs.ErrNotExist) {
			return entry, false, nil
		}
		return entry, err == nil && entry.Principal == principal && entry.Holder == label, err
	}
	if _, ok, err := mine(); !ok {
		return err
	}
	lock, err := records.Lock(handle)
	if err != nil {
		return err
	}
	defer lock.Close()
	entry, ok, err := mine()
	if !ok {
		return err
	}
	entry.Holder = ""
	return lock.Write(recordVersion, entry)
}
