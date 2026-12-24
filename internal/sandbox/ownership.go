package sandbox

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// DefaultLease is long because a client edits files without calling the adapter.
const DefaultLease = 30 * time.Minute

// Label is the adapter's label for one connection. Zero means no connection.
type Label = [32]byte

// Caller is who a call comes from, never part of a request. A real backend takes
// the principal from its own configuration and the label from the adapter.
type Caller struct {
	Principal string
	Label     Label
}

func (by Caller) label() string { return hex.EncodeToString(by.Label[:]) }

// Records outlive a Sandbox, as a file outlives a backend process. The JSON maps
// each handle to a record. If it is missing or damaged, every request is refused.
type Records struct{ JSON []byte }

type record struct {
	Principal  string
	Base       string
	Created    time.Time
	Holder     string // A label, or empty after a release.
	LeaseEnd   time.Time
	TakenOver  bool
	Unresolved bool
	Link       string // Content of the worktree's .git file.

	// The last publication. Its commit was made only if HEAD is that commit.
	Request, Parent, Commit string
	// The request of an unfinished publication of Parent.
	Previous string
}

func (r *Records) load() (map[string]record, bool) {
	var lanes map[string]record
	err := json.Unmarshal(r.JSON, &lanes)
	return lanes, err == nil && lanes != nil
}

func (r *Records) save(lanes map[string]record) {
	data, err := json.Marshal(lanes)
	if err != nil {
		panic(err) // Only a clock beyond the year 9999 can cause this.
	}
	r.JSON = data
}

// lanesLocked returns all records, or false if the caller has no principal here.
func (s *Sandbox) lanesLocked(by Caller) (map[string]record, bool) {
	lanes, ok := s.records.load()
	return lanes, ok && by.Principal != "" && s.allowed[by.Principal]
}

// findLocked authorizes the principal before it reveals anything about a handle.
func (s *Sandbox) findLocked(by Caller, handle string) (record, contract.Reason) {
	lanes, ok := s.lanesLocked(by)
	if !ok {
		return record{}, contract.BackendUnavailable
	}
	if lanes[handle].Principal != by.Principal {
		return record{}, contract.UnknownWorkspace
	}
	return lanes[handle], ""
}

// heldLocked reports whether a lease still runs. If the clock moved back, it cuts
// the lease to the configured length, and the caller must save the record.
func (s *Sandbox) heldLocked(lane *record) bool {
	now := s.Now()
	if limit := now.Add(s.Lease); lane.LeaseEnd.After(limit) {
		lane.LeaseEnd = limit
	}
	return lane.Holder != "" && lane.LeaseEnd.After(now)
}

// renewLocked follows an accepted call that names the handle.
func (s *Sandbox) renewLocked(by Caller, handle string) {
	if lane, _ := s.findLocked(by, handle); lane.Holder == by.label() {
		lane.LeaseEnd = s.Now().Add(s.Lease)
		s.saveLocked(handle, lane)
	}
}

// begin lets the holder start a write. The caller must call end once, when the
// write is over, and say whether it was accepted. Until then nobody can claim the
// workspace or start another write. A killed backend forgets that a write was
// running, so mark one with several effects before the first of them. With local,
// an unresolved publication does not prevent the write.
func (s *Sandbox) begin(by Caller, handle string, local bool) (end func(accepted bool), reason contract.Reason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if by.Label == (Label{}) {
		return nil, contract.BackendUnavailable
	}
	lane, reason := s.findLocked(by, handle)
	switch {
	case reason != "":
		return nil, reason
	case s.busy[handle]:
		return nil, contract.Busy
	case lane.Holder != by.label():
		return nil, contract.NotHolder
	case lane.Unresolved && !local:
		return nil, contract.Unresolved
	}
	s.busy[handle] = true
	return func(accepted bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.busy, handle)
		if accepted {
			s.renewLocked(by, handle)
		}
	}, ""
}

// mark changes the record of the running write. It does not authorize the caller
// again, because a write that has started runs to its end. Without a readable
// record it changes nothing and returns false.
func (s *Sandbox) mark(handle string, change func(*record)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	lanes, ok := s.records.load()
	lane, found := lanes[handle]
	if !ok || !found {
		return false
	}
	change(&lane)
	s.saveLocked(handle, lane)
	return true
}

func (s *Sandbox) saveLocked(handle string, lane record) {
	lanes, _ := s.records.load()
	lanes[handle] = lane
	s.records.save(lanes)
}

func refuse(version int, reason contract.Reason) contract.Response {
	return contract.Response{Version: version, Outcome: contract.Refused, Reason: reason}
}

// Read supports only the lanes operation.
func (s *Sandbox) Read(_ context.Context, by Caller, req contract.Request) contract.Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	lanes, ok := s.lanesLocked(by)
	if !ok || req.Operation != contract.Lanes {
		return refuse(req.Version, contract.BackendUnavailable)
	}
	if req.Repository != "" && req.Repository != "sample" {
		return contract.Response{Version: req.Version, Outcome: contract.Refused, Reason: contract.NotFound, Field: "repository"}
	}
	list := contract.LaneList{Synthetic: true, Repositories: []string{"sample"}, Lanes: []contract.Lane{}}
	for _, handle := range slices.Sorted(maps.Keys(lanes)) {
		lane := lanes[handle]
		if lane.Principal != by.Principal {
			continue
		}
		holder := contract.HolderNone
		if held := s.heldLocked(&lane); lane.Holder == by.label() {
			holder = contract.HolderSelf // Also after the lease, until another claim.
		} else if held {
			holder = contract.HolderOther
		}
		lanes[handle] = lane
		list.Lanes = append(list.Lanes, contract.Lane{Handle: handle, Repository: "sample", Base: lane.Base,
			CreatedAt: lane.Created.UTC().Format(time.RFC3339), Holder: holder, Unresolved: lane.Unresolved && !s.busy[handle]})
	}
	s.records.save(lanes)
	return contract.Response{Version: req.Version, Outcome: contract.OK, Data: list}
}

// Claim makes the caller the holder. It changes nothing but the record.
func (s *Sandbox) Claim(_ context.Context, by Caller, req contract.ClaimRequest) contract.Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	if by.Label == (Label{}) {
		return refuse(req.Version, contract.BackendUnavailable)
	}
	lane, reason := s.findLocked(by, req.Handle)
	if reason != "" {
		return refuse(req.Version, reason)
	}
	if s.busy[req.Handle] {
		return refuse(req.Version, contract.Busy)
	}
	res := refuse(req.Version, contract.Held)
	held := s.heldLocked(&lane)
	if lane.Holder == by.label() || !held {
		lane.TakenOver = lane.TakenOver || lane.Holder != by.label()
		lane.Holder, lane.LeaseEnd = by.label(), s.Now().Add(s.Lease)
		res = contract.Response{Version: req.Version, Outcome: contract.OK, Data: contract.Claimed{
			Workspace:    contract.Workspace{Repository: "sample", Base: lane.Base, Handle: req.Handle},
			LeaseSeconds: int64(s.Lease / time.Second), Unresolved: lane.Unresolved, TakenOver: lane.TakenOver,
		}}
	}
	s.saveLocked(req.Handle, lane)
	return res
}

// Release ends the leases that the caller's label still holds, except where a
// write is running.
func (s *Sandbox) Release(_ context.Context, by Caller, req contract.ReleaseLeasesRequest) contract.Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	lanes, ok := s.lanesLocked(by)
	if !ok || by.Label == (Label{}) {
		return refuse(req.Version, contract.BackendUnavailable)
	}
	for handle, lane := range lanes {
		if lane.Principal == by.Principal && lane.Holder == by.label() && !s.busy[handle] {
			lane.Holder = ""
			lanes[handle] = lane
		}
	}
	s.records.save(lanes)
	return contract.Response{Version: req.Version, Outcome: contract.OK}
}
