package sandbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

var (
	alice  = Caller{"alice", Label{1}}
	second = Caller{"alice", Label{2}} // Another connection of the same principal.
	copied = Caller{"bob", Label{1}}   // Another principal with a copied label.
)

// ownership has one workspace, work-1, prepared by alice at a fixed time.
type ownership struct {
	*Sandbox
	t    *testing.T
	base string
	now  time.Time
}

func newOwnership(t *testing.T) *ownership {
	t.Helper()
	dir := t.TempDir()
	s, err := New(t.Context(), dir, "alice", "bob")
	if err != nil {
		t.Fatal(err)
	}
	o := &ownership{s, t, revision(t.Context(), filepath.Join(dir, "sample.git"), "refs/heads/main"), time.Unix(1<<30, 0)}
	s.Now = func() time.Time { return o.now }
	if res := o.prepare(alice); res.Outcome != contract.OK {
		t.Fatalf("prepare: %+v", res)
	}
	return o
}

// The helpers call the contract, as an adapter would.
func (o *ownership) prepare(by Caller) contract.Response {
	return contract.Prepare(o.t.Context(), func(ctx context.Context, req contract.PrepareRequest) contract.Response {
		return o.Prepare(ctx, by, req)
	}, 1, fmt.Appendf(nil, `{"repository":"sample","base":%q}`, o.base))
}

func (o *ownership) preview(by Caller, handle string) contract.Response {
	return contract.Preview(o.t.Context(), func(ctx context.Context, req contract.PreviewRequest) contract.Response {
		return o.Preview(ctx, by, req)
	}, 1, fmt.Appendf(nil, `{"handle":%q}`, handle))
}

func (o *ownership) claim(by Caller, handle string) contract.Response {
	return contract.Claim(o.t.Context(), func(ctx context.Context, req contract.ClaimRequest) contract.Response {
		return o.Claim(ctx, by, req)
	}, 1, fmt.Appendf(nil, `{"handle":%q}`, handle))
}

func (o *ownership) release(by Caller) contract.Response {
	return contract.ReleaseLeases(o.t.Context(), func(ctx context.Context, req contract.ReleaseLeasesRequest) contract.Response {
		return o.Release(ctx, by, req)
	}, 1)
}

func (o *ownership) lanes(by Caller, args string) contract.Response {
	return contract.Read(o.t.Context(), func(ctx context.Context, req contract.Request) contract.Response {
		return o.Read(ctx, by, req)
	}, 1, contract.Lanes, []byte(args))
}

func (o *ownership) refused(got contract.Response, reason contract.Reason) {
	o.t.Helper()
	if want := (contract.Response{Version: 1, Outcome: contract.Refused, Reason: reason}); got != want {
		o.t.Fatalf("got %+v, want %+v", got, want)
	}
}

func (o *ownership) claimed(got contract.Response, unresolved, takenOver bool) {
	o.t.Helper()
	want := contract.Response{Version: 1, Outcome: contract.OK, Data: contract.Claimed{
		Workspace: contract.Workspace{Repository: "sample", Base: o.base, Handle: "work-1"}, LeaseSeconds: 1800, Unresolved: unresolved, TakenOver: takenOver}}
	if got != want {
		o.t.Fatalf("got %+v, want %+v", got, want)
	}
}

// holder checks what a caller sees in lanes, where work-1 is the only workspace.
func (o *ownership) holder(by Caller, want string) {
	o.t.Helper()
	list, ok := o.lanes(by, `{}`).Data.(contract.LaneList)
	if !ok || len(list.Lanes) != 1 || list.Lanes[0] != (contract.Lane{Handle: "work-1", Repository: "sample", Base: o.base,
		CreatedAt: "2004-01-10T13:37:04Z", Holder: want}) {
		o.t.Fatalf("got %+v, want holder %s", list, want)
	}
}

func TestOwnershipClaim(t *testing.T) {
	o := newOwnership(t)
	dir := o.Resolve(alice, "work-1")
	note := filepath.Join(dir, "note")
	if err := os.WriteFile(note, []byte("unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	o.holder(alice, "self")
	o.holder(second, "other")
	o.holder(Caller{Principal: "alice"}, "other") // Without a connection.
	o.claimed(o.claim(alice, "work-1"), false, false)
	o.refused(o.claim(second, "work-1"), "held")
	if got := o.preview(second, "work-1"); got.Outcome != contract.OK {
		t.Fatalf("a reader needs no claim: %+v", got)
	}

	o.now = o.now.Add(30*time.Minute - time.Second)
	o.refused(o.claim(second, "work-1"), "held")
	o.now = o.now.Add(time.Second)
	o.holder(alice, "self") // The holder can continue, but others can claim.
	o.holder(second, "none")
	o.claimed(o.claim(second, "work-1"), false, true)
	o.claimed(o.claim(second, "work-1"), false, true) // A repeat keeps the warning.
	o.holder(second, "self")
	o.holder(alice, "other")
	o.refused(o.claim(alice, "work-1"), "held")
	if content, err := os.ReadFile(note); err != nil || string(content) != "unfinished" || o.Resolve(second, "work-1") != dir {
		t.Fatal("a claim changed the files")
	}
}

func TestOwnershipParallelClaims(t *testing.T) {
	o := newOwnership(t)
	o.now = o.now.Add(time.Hour)
	results := make([]contract.Response, 8)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i] = o.claim(Caller{"alice", Label{9, byte(i)}}, "work-1") })
	}
	wg.Wait()
	won := 0
	for _, got := range results {
		if got.Outcome == contract.OK {
			o.claimed(got, false, true)
			won++
		} else {
			o.refused(got, "held")
		}
	}
	if won != 1 {
		t.Fatalf("%d claims succeeded", won)
	}
}

func TestOwnershipLease(t *testing.T) {
	o := newOwnership(t)
	later := func(d time.Duration) { o.now = o.now.Add(d) }

	// An accepted call of the holder renews the lease, also after it has ended.
	later(29 * time.Minute)
	if got := o.preview(alice, "work-1"); got.Outcome != contract.OK {
		t.Fatal(got)
	}
	later(29 * time.Minute)
	o.refused(o.claim(second, "work-1"), "held")
	later(time.Hour)
	o.holder(second, "none")
	if got := o.preview(alice, "work-1"); got.Outcome != contract.OK {
		t.Fatal(got)
	}
	o.refused(o.claim(second, "work-1"), "held")

	// Nothing else does: another reader, a call without the handle, a refusal.
	later(20 * time.Minute)
	if got := o.preview(second, "work-1"); got.Outcome != contract.OK {
		t.Fatal(got)
	}
	o.holder(alice, "self")
	if err := os.Rename(filepath.Join(o.root, "work-1"), filepath.Join(o.root, "moved")); err != nil {
		t.Fatal(err)
	}
	o.refused(o.preview(alice, "work-1"), "")
	later(10 * time.Minute)
	o.claimed(o.claim(second, "work-1"), false, true)

	// A clock that moved back cannot extend the lease beyond its length.
	later(-24 * time.Hour)
	o.refused(o.claim(alice, "work-1"), "held")
	later(30 * time.Minute)
	o.claimed(o.claim(alice, "work-1"), false, true)

	// A read is enough to cut it.
	later(-24 * time.Hour)
	o.holder(second, "other")
	later(30 * time.Minute)
	o.claimed(o.claim(second, "work-1"), false, true)

	// A repeated claim renews it.
	later(29 * time.Minute)
	o.claimed(o.claim(second, "work-1"), false, true)
	later(2 * time.Minute)
	o.refused(o.claim(alice, "work-1"), "held")
}

func TestOwnershipRelease(t *testing.T) {
	o := newOwnership(t)
	ok := contract.Response{Version: 1, Outcome: contract.OK}
	for _, by := range []Caller{second, copied} {
		if got := o.release(by); got != ok {
			t.Fatal(got)
		}
		o.holder(alice, "self") // Neither of them held it.
	}
	if got := o.release(alice); got != ok {
		t.Fatal(got)
	}
	o.holder(alice, "none")
	o.holder(second, "none")
	o.claimed(o.claim(second, "work-1"), false, true) // At once, without waiting for the lease.
	if got := o.release(alice); got != ok {
		t.Fatal(got)
	}
	o.holder(second, "self") // A late release does not affect the new holder.
}

func TestOwnershipPrincipal(t *testing.T) {
	o := newOwnership(t)
	// A foreign handle and an unknown one give equal replies.
	for _, handle := range []string{"work-1", "work-9"} {
		o.refused(o.claim(copied, handle), "unknown_workspace")
		o.refused(o.preview(copied, handle), "unknown_workspace")
	}
	if list, ok := o.lanes(copied, `{"repository":"sample"}`).Data.(contract.LaneList); !ok || len(list.Lanes) != 0 {
		t.Fatalf("another principal sees %+v", list)
	}
	if got := o.lanes(alice, `{"repository":"other"}`); got.Reason != contract.NotFound || got.Field != "repository" {
		t.Fatal(got)
	}
	if got := o.Read(t.Context(), alice, contract.Request{Version: 1, Operation: contract.Status}); got.Reason != contract.BackendUnavailable {
		t.Fatal(got)
	}
	o.allowed[""] = true // An empty principal is none, whatever the configuration.
	before := string(o.records.JSON)
	unavailable := func(by Caller) {
		t.Helper()
		o.refused(o.prepare(by), "backend_unavailable")
		o.refused(o.claim(by, "work-1"), "backend_unavailable")
		o.refused(o.claim(by, "work-9"), "backend_unavailable")
		o.refused(o.release(by), "backend_unavailable")
	}
	for _, by := range []Caller{{"", Label{1}}, {"carol", Label{1}}} {
		unavailable(by)
		o.refused(o.preview(by, "work-1"), "backend_unavailable")
		o.refused(o.lanes(by, `{}`), "backend_unavailable")
	}
	unavailable(Caller{Principal: "alice"}) // Without a connection there is no holder.
	if got := o.preview(Caller{Principal: "alice"}, "work-1"); got.Outcome != contract.OK {
		t.Fatal(got)
	}
	if entries, err := filepath.Glob(filepath.Join(o.root, "work-*")); err != nil || len(entries) != 1 || string(o.records.JSON) != before {
		t.Fatal("a refused call changed something")
	}
}

// A gap in the numbers must not give away the handle of another workspace.
func TestOwnershipNumbering(t *testing.T) {
	o := newOwnership(t)
	foreign := record{Principal: "bob", Base: o.base}
	o.records.save(map[string]record{"work-2": foreign})
	if got, ok := o.prepare(alice).Data.(contract.Workspace); !ok || got.Handle != "work-3" {
		t.Fatalf("got %+v", got)
	}
	if lanes, _ := o.records.load(); lanes["work-2"] != foreign {
		t.Fatalf("got %+v", lanes)
	}
}
