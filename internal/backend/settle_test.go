//go:build linux || darwin

package backend

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/workspace"
)

// unfinished is a publication that ended behind the step at, and the argument of
// a claim and a preview of its workspace.
func unfinished(t *testing.T, at string) (f *publishing, argument string) {
	t.Helper()
	f = newParallelPublishing(t)
	f.stop(at, f.request())
	want(t, f.lanes(), `"unresolved":true`)
	return f, `{"handle":"` + f.handle + `"}`
}

// claimAs claims the workspace after the lease of the publisher has ended.
func (f *publishing) claimAs(session, argument string) string {
	f.t.Helper()
	f.setLease(f.handle, -1)
	return f.call(f.loaded(), session, "claim", argument)
}

func TestClaimAndPreviewSettle(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"claim", "preview"} {
		for at, pushed := range map[string]bool{"committed": false, "pushed": true} {
			t.Run(operation+" "+at, func(t *testing.T) {
				t.Parallel()
				f, argument := unfinished(t, at)
				remote, pushes, pulls := f.remote(), f.pushes, len(f.pulls)
				got := ""
				if operation == "claim" {
					got = f.claimAs("two", argument)
				} else {
					got = f.call(f.loaded(), "one", "preview", argument)
				}
				want(t, got, `"outcome":"ok"`)
				if operation == "claim" {
					want(t, got, `"unresolved":`+map[bool]string{true: "false", false: "true"}[pushed])
				} else if pushed {
					want(t, got, `"tip":"`+remote+`"`)
				}
				want(t, f.lanes(), `"unresolved":`+map[bool]string{true: "false", false: "true"}[pushed])
				if f.commits() != "1" || f.remote() != remote || f.pushes != pushes || len(f.pulls) != pulls {
					t.Error("settling had an effect:", f.commits(), f.pushes, len(f.pulls))
				}
			})
		}
	}
}

// The record can be the last thing that names a commit, so only publish gives it up.
func TestSettleKeepsDroppedCommit(t *testing.T) {
	t.Parallel()
	f, argument := unfinished(t, "committed")
	f.git("-C", f.dir, "reset", "-q", "--hard", f.base)
	f.git("-C", f.dir, "reflog", "expire", "--expire=now", "--all")
	f.git("-C", f.dir, "update-ref", "-d", "ORIG_HEAD")
	want(t, f.call(f.loaded(), "one", "preview", argument), `"outcome":"ok"`)
	want(t, f.lanes(), `"unresolved":true`)
	want(t, f.claimAs("two", argument), `"unresolved":true`)
	f.stays(f.retire("two"), `"unresolved"`)
}

// A crash behind the move of HEAD leaves the index old. A claim finishes it.
func TestClaimSettlesTheIndex(t *testing.T) {
	t.Parallel()
	f, argument := unfinished(t, "committed")
	f.git("-C", f.dir, "reset", "--quiet", "HEAD^", "--", "a.txt")
	f.fixture.edit(f.handle, func(record map[string]any) {
		record["publication"].(map[string]any)["before"] = map[string]any{}
	})
	if f.out("-C", f.dir, "ls-files", "a.txt") != "" {
		t.Fatal("the index has the file")
	}
	want(t, f.claimAs("two", argument), `"unresolved":true`)
	if f.out("-C", f.dir, "ls-files", "a.txt") != "a.txt" {
		t.Error("the index is still old")
	}
}

// Without an unfinished publication, neither asks the server for more than it
// did before: claim nothing, and preview one read.
func TestNothingUnfinishedReadsNothing(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	argument := `{"handle":"` + f.handle + `"}`
	f.published(f.publish("one", f.request()))
	before := f.requests.Load()
	want(t, f.call(f.loaded(), "one", "claim", argument), `"unresolved":false`)
	if after := f.requests.Load(); after != before {
		t.Error("claim asked the server", after-before, "times")
	}
	// Also for a commit of the branch that the clone does not have, which a
	// settling would fetch.
	preview := func() int64 {
		before := f.requests.Load()
		want(t, f.call(f.loaded(), "one", "preview", argument), `"outcome":"ok"`)
		return f.requests.Load() - before
	}
	read := preview()
	f.pushAnother(f.remote())
	if asked := preview(); asked != read {
		t.Error("the preview asked the server", asked, "times, not", read)
	}
}

// pushAnother puts a commit on the branch of the workspace that the clone does
// not have, above parent.
func (f *publishing) pushAnother(parent string) {
	f.t.Helper()
	tree := f.out("-C", "seed", "rev-parse", "HEAD^{tree}")
	other := f.out("-C", "owner/name.git", "-c", "user.name=a", "-c", "user.email=a@example.invalid",
		"commit-tree", "-m", "other", "-p", parent, tree)
	f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle, other)
}

// What cannot be read or proven stays unfinished, and fails no claim.
func TestUnfinishedStays(t *testing.T) {
	t.Parallel()
	for name, arrange := range map[string]func(f *publishing){
		"the remote cannot be read": func(f *publishing) { f.hideBranch.Store(true) },
		// Another commit in the place of the recorded one.
		"nothing is proven": func(f *publishing) {
			f.git("-C", f.dir, "-c", "user.name=a", "-c", "user.email=a@example.invalid",
				"commit", "--quiet", "--amend", "-m", "other")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, argument := unfinished(t, "committed")
			r := finishing(f.request())
			arrange(f)
			want(t, f.publish("one", r), `"outcome":"refused","reason":"unresolved"`)
			want(t, f.lanes(), `"unresolved":true`)
			want(t, f.claimAs("two", argument), `"outcome":"ok"`, `"unresolved":true`)
			got := f.call(f.loaded(), "two", "preview", argument)
			if name == "the remote cannot be read" {
				want(t, got, `"outcome":"ok"`)
				if strings.Contains(got, `"tip"`) {
					t.Error(got)
				}
			} else { // The snapshot for a discard, with a word about the commit.
				want(t, got, `"outcome":"ok"`, "HEAD must be a commit that pr-guard made", `"evidence":"failed"`)
			}
			want(t, f.lanes(), `"unresolved":true`)
			if f.pushes != 0 {
				t.Error("pushed")
			}
		})
	}
}

// A slow remote costs a bounded time, and the claim keeps its lease.
func TestClaimWithASlowRemote(t *testing.T) {
	t.Parallel()
	f, argument := unfinished(t, "committed")
	f.hooks.tipLimit = 1 * time.Second
	f.stopped.Store(true) // The server answers nothing.
	start := time.Now()
	want(t, f.claimAs("two", argument), `"outcome":"ok"`, `"unresolved":true`)
	if took := time.Since(start); took > 5*time.Second {
		t.Error("the claim took", took)
	}
	// The lease counts from the end of the claim, after the wait for the remote.
	if lease := f.leaseEnd(f.handle).Sub(start); lease < 30*time.Minute+f.hooks.tipLimit {
		t.Error("the lease has", lease)
	}
	// One read, not one to settle and another one for the report.
	before := f.requests.Load()
	want(t, f.call(f.loaded(), "two", "preview", argument), `"outcome":"ok"`)
	if asked := f.requests.Load() - before; asked != 1 {
		t.Error("the preview asked the server", asked, "times")
	}
}

// The limit holds for all of the settling, also for a fetch after the first read.
func TestClaimWithASlowFetch(t *testing.T) {
	t.Parallel()
	f, argument := unfinished(t, "pushed")
	f.pushAnother(f.remote())
	f.hooks.tipLimit = 2 * time.Second
	f.hangFetch.Store(true)
	start := time.Now()
	want(t, f.claimAs("two", argument), `"outcome":"ok"`, `"unresolved":true`)
	if took := time.Since(start); took > 6*time.Second {
		t.Error("the claim took", took)
	}
	f.hangFetch.Store(false)
	// Restore the default tipLimit so the settling read and fetch do not inherit the 2s slow-fetch timeout.
	f.hooks.tipLimit = 0
	want(t, f.call(f.loaded(), "two", "claim", argument), `"unresolved":false`)
}

// While a preview waits for the forge, the workspace is not locked: a release
// works, another connection can claim, and lanes still shows the publication.
func TestSettlingWaitsWithoutTheLock(t *testing.T) {
	t.Parallel()
	for _, hanging := range []string{"read", "fetch"} {
		t.Run(hanging, func(t *testing.T) {
			t.Parallel()
			f, argument := unfinished(t, "committed")
			f.hooks.tipLimit = 3 * time.Second
			if hanging == "read" {
				f.stopped.Store(true)
			} else {
				f.pushAnother(f.base)
				f.hangFetch.Store(true)
			}
			cfg, done := f.loaded(), make(chan string)
			go func() { done <- f.call(cfg, "two", "preview", argument) }()
			for end := time.Now().Add(10 * time.Second); f.hung.Load() == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the preview did not reach the forge")
				}
			}
			f.call(cfg, "one", "release", `{}`)
			want(t, f.lanes(), `"unresolved":true`)
			want(t, f.call(cfg, "three", "claim", argument), `"outcome":"ok"`, `"unresolved":true`)
			want(t, <-done, `"outcome":"ok"`)
		})
	}
}

// A recorded merge or push of a refresh stays as it is: nothing is settled, and
// the claim still reports the workspace as unresolved.
func TestSettlingLeavesARefreshAlone(t *testing.T) {
	t.Parallel()
	held := func(base string) map[string]any {
		return map[string]any{"head": base, "base": base, "tree": base, "conflicts": []string{"a.txt"},
			"stages": "", "held": true}
	}
	for name, value := range map[string]func(base string) (string, any){
		"merge": func(base string) (string, any) {
			return "merge", map[string]any{"head": base, "commit": base, "base": base}
		},
		"push":       func(base string) (string, any) { return "unpushed", base },
		"held merge": func(base string) (string, any) { return "merge", held(base) },
		"stopped abort": func(base string) (string, any) {
			merge := held(base)
			merge["aborting"] = true
			return "merge", merge
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, argument := unfinished(t, "pushed")
			key, recorded := value(f.base)
			f.fixture.edit(f.handle, func(record map[string]any) { record[key] = recorded })
			before := f.requests.Load()
			want(t, f.claimAs("two", argument), `"outcome":"ok"`, `"unresolved":true`)
			if asked := f.requests.Load() - before; asked != 0 {
				t.Error("the claim asked the server", asked, "times")
			}
			want(t, f.lanes(), `"unresolved":true`)
		})
	}
}

// A merge or a removal that is recorded while the forge answers stops the settling too.
func TestSettlingAfterAnotherRecord(t *testing.T) {
	t.Parallel()
	f, _ := unfinished(t, "committed")
	cfg := f.loaded()
	view, err := workspace.Look(cfg.StateDir, cfg.WorkspaceDir, cfg.Principal, f.handle)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]any{
		"merge":   map[string]any{"head": f.base, "commit": f.base, "base": f.base},
		"removal": map[string]any{"kept": []any{}, "root": 1},
	} {
		f.fixture.edit(f.handle, func(record map[string]any) { record[key] = value })
		turn, err := view.Settling()
		if turn != nil {
			turn.Close()
		}
		if turn != nil || err != nil {
			t.Error(key, turn, err)
		}
		f.fixture.edit(f.handle, func(record map[string]any) { delete(record, key) })
	}
	turn, err := view.Settling()
	if err != nil || turn == nil {
		t.Fatal(turn, err)
	}
	turn.Close()
}

// What was read for one publication does not settle another one.
func TestSettlingAnotherPublication(t *testing.T) {
	t.Parallel()
	f, _ := unfinished(t, "committed")
	cfg := f.loaded()
	view, err := workspace.Look(cfg.StateDir, cfg.WorkspaceDir, cfg.Principal, f.handle)
	if err != nil {
		t.Fatal(err)
	}
	f.fixture.edit(f.handle, func(record map[string]any) {
		record["publication"].(map[string]any)["commit"] = f.base
	})
	turn, err := view.Settling()
	if turn != nil {
		turn.Close()
	}
	if turn != nil || err != nil {
		t.Error(turn, err)
	}
}

// hang answers nothing for longer than the adapter waits after SIGTERM.
func hang(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(10 * time.Second):
	}
	panic(http.ErrAbortHandler)
}
