package workspace

import (
	"errors"

	"github.com/mikomiel/pr-guard/internal/store"
)

// Unfinished reports whether a publication of the workspace has no confirmed end,
// no merge or push of a refresh and no removal is recorded and, when Look read it,
// no write was running.
func (v *View) Unfinished() bool { return v.entry.settles() }

// settles reports whether the publication is the unfinished write that can be
// settled. A recorded merge or push of a refresh is left to the refresh, and a
// recorded removal to Retire.
func (r record) settles() bool {
	return r.Unresolved && r.Publication != nil && r.Merge == nil && r.Unpushed == "" && r.Removal == nil
}

// Settling takes the lock of the record to settle an unfinished publication. The
// holder and the lease do not matter, because nothing is written for a client.
// It returns nil if a write holds the lock, or if the publication that v saw is
// not the unfinished one any more: what was read for it does not fit another.
func (v *View) Settling() (*Publication, error) {
	restrictUmask()
	records, err := store.Open(v.stateDir, recordKind)
	if err != nil {
		return nil, unavailable(err)
	}
	lock, err := lockShortly(records, v.Handle)
	if err != nil {
		records.Close()
		if errors.Is(err, store.ErrBusy) {
			return nil, nil
		}
		return nil, unavailable(err)
	}
	entry, err := owned(records, v.principal, v.Handle)
	p := &Publication{View: v, records: records, turn: &turn{lock, entry}}
	if err != nil || !entry.settles() || entry.Publication.Commit != v.entry.Publication.Commit {
		p.Close()
		return nil, err
	}
	return p, nil
}
