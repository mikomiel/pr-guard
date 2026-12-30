//go:build linux || darwin

package backend

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/store"
)

// newConflicting is a pull request that Forgejo does not call mergeable. The
// target branch has another version of its file if both is true.
func newConflicting(t *testing.T, both bool) *holding {
	t.Helper()
	forget := func() { lastPlan.head, lastPlan.target, lastPlan.failed = "", "", time.Time{} }
	forget()
	t.Cleanup(forget)
	f := newHolding(t)
	f.conflict = true
	if both {
		f.advance("a.txt", "theirs\n")
	} else {
		f.advance("n.txt", "new\n")
	}
	return f
}

func (f *holding) noStep() {
	f.t.Helper()
	got := f.state()
	want(f.t, got, `"outcome":"ok"`, `"findings":[]`)
	if strings.Contains(got, `"next_step"`) {
		f.t.Error("a next step:", got)
	}
}

// kept is what a read must not change: the record, the refs, the index and the
// files of the workspace.
func (f *holding) kept() string {
	f.t.Helper()
	clone := filepath.Join(f.fixture.state, "clones", "sample.git")
	kept := f.publishing.head() + f.content("a.txt") + f.out("--git-dir", clone, "for-each-ref")
	for _, name := range []string{filepath.Join(f.fixture.state, "workspaces", f.handle+".json"),
		filepath.Join(clone, "worktrees", f.handle, "index")} {
		data, err := os.ReadFile(name)
		if err != nil {
			f.t.Fatal(err)
		}
		kept += string(data)
	}
	return kept
}

func (f *holding) replace(old, by string) {
	f.configuration = strings.Replace(f.configuration, old, by, 1)
}

func TestConflictOnForgejo(t *testing.T) {
	f := newConflicting(t, true)
	f.put(filepath.Join(f.dir, "a.txt"), "not published\n")
	before := f.kept()
	// A write that runs has these locks.
	for kind, name := range map[string]string{"workspaces": f.handle, "clones": "sample"} {
		records, err := store.Open(f.fixture.state, kind)
		if err != nil {
			t.Fatal(err)
		}
		defer records.Close()
		lock, err := records.Lock(name)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
	}
	want(t, f.state(), `"next_step":"refresh"`)
	want(t, f.ask("one", "wait_event", `{"pull_request":1,"after":0,"timeout_ms":60000,"until":"settled"}`), `"event":"settled"`)
	if after := f.kept(); after != before {
		t.Errorf("changed: %s\nbefore: %s", after, before)
	}
}

// Without a proven conflict, the answer is as before.
func TestNoConflictOnForgejo(t *testing.T) {
	for name, change := range map[string]func(*holding){
		"no conflict":  nil,
		"no state_dir": func(f *holding) { f.replace(`state_dir = "`+f.fixture.state+"\"\n", "") },
		"missing pull ref": func(f *holding) {
			f.replace(`state_dir = "`+f.fixture.state+`"`, `state_dir = "`+t.TempDir()+`"`)
			f.replace(`principal = "agent"`, `principal = "other"`)
		},
		"another branch": func(f *holding) { f.pulls[0].base = "other" },
		"draft":          func(f *holding) { f.draft = true },
		"no fetch":       func(f *holding) { f.refuseFetch = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newConflicting(t, change != nil)
			var told bytes.Buffer
			old := diagnostics
			t.Cleanup(func() { diagnostics = old })
			diagnostics = &told
			if change != nil {
				change(f)
			}
			f.noStep()
			failed := "pr-guard: backend: cannot plan the merge of the target branch\n"
			if name != "no fetch" && name != "missing pull ref" {
				failed = ""
			}
			if told.String() != failed {
				t.Errorf("told %q, want %q", told.String(), failed)
			}
		})
	}
}

func TestCrossHostConflictOnForgejo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		both  bool
		setup func(*holding, *testing.T)
	}{
		{
			name: "another principal",
			both: true,
			setup: func(f *holding, _ *testing.T) {
				f.replace(`principal = "agent"`, `principal = "other"`)
			},
		},
		{
			name: "fresh state_dir",
			both: true,
			setup: func(f *holding, t *testing.T) {
				f.replace(`state_dir = "`+f.fixture.state+`"`, `state_dir = "`+t.TempDir()+`"`)
				f.replace(`principal = "agent"`+"\n", "")
			},
		},
		{
			name: "no conflict cross-host",
			both: false,
			setup: func(f *holding, t *testing.T) {
				f.replace(`state_dir = "`+f.fixture.state+`"`, `state_dir = "`+t.TempDir()+`"`)
				f.replace(`principal = "agent"`+"\n", "")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConflicting(t, tc.both)
			f.git("-C", "owner/name.git", "update-ref", "refs/pull/1/head", f.head)
			var told bytes.Buffer
			old := diagnostics
			t.Cleanup(func() { diagnostics = old })
			diagnostics = &told
			tc.setup(f, t)
			if tc.both {
				want(t, f.state(), `"next_step":"refresh"`)
				want(t, f.ask("one", "wait_event", `{"pull_request":1,"after":0,"timeout_ms":60000,"until":"settled"}`), `"event":"settled"`)
			} else {
				f.noStep()
			}
			if told.Len() != 0 {
				t.Errorf("told %q, want empty", told.String())
			}
		})
	}
}

func TestConflictRejectsUntrustedStateDir(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*holding, *testing.T)
	}{
		{
			name: "symlinked state_dir (no principal)",
			setup: func(f *holding, t *testing.T) {
				link := filepath.Join(t.TempDir(), "state-link")
				if err := os.Symlink(f.fixture.state, link); err != nil {
					t.Fatal(err)
				}
				f.replace(`state_dir = "`+f.fixture.state+`"`, `state_dir = "`+link+`"`)
				f.replace(`principal = "agent"`+"\n", "")
			},
		},
		{
			name: "symlinked state_dir (with principal)",
			setup: func(f *holding, t *testing.T) {
				link := filepath.Join(t.TempDir(), "state-link")
				if err := os.Symlink(f.fixture.state, link); err != nil {
					t.Fatal(err)
				}
				f.replace(`state_dir = "`+f.fixture.state+`"`, `state_dir = "`+link+`"`)
			},
		},
		{
			name: "group-writable state_dir (no principal)",
			setup: func(f *holding, t *testing.T) {
				if err := os.Chmod(f.fixture.state, 0o770); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(f.fixture.state, 0o700) })
				f.replace(`principal = "agent"`+"\n", "")
			},
		},
		{
			name: "group-writable clones dir (no principal)",
			setup: func(f *holding, t *testing.T) {
				clones := filepath.Join(f.fixture.state, "clones")
				if err := os.Chmod(clones, 0o770); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(clones, 0o700) })
				f.replace(`principal = "agent"`+"\n", "")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConflicting(t, true)
			f.git("-C", "owner/name.git", "update-ref", "refs/pull/1/head", f.head)
			var told bytes.Buffer
			old := diagnostics
			t.Cleanup(func() { diagnostics = old })
			diagnostics = &told
			tc.setup(f, t)
			cfg := f.loaded()
			_, token, err := connect(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			before := f.requests.Load()
			if planConflict(t.Context(), cfg, cfg.Repositories[0], 1, f.head, "", token) {
				t.Error("planned conflict in untrusted state_dir")
			}
			if got := f.requests.Load(); got != before {
				t.Errorf("requests=%d, want %d (Git ran against untrusted state_dir)", got, before)
			}
			if want := "pr-guard: backend: cannot plan the merge of the target branch\n"; told.String() != want {
				t.Errorf("told %q, want %q", told.String(), want)
			}
			told.Reset()
			lastPlan.failed = time.Time{}
			f.noStep()
			if want := "pr-guard: backend: cannot plan the merge of the target branch\n"; told.String() != want {
				t.Errorf("noStep told %q, want %q", told.String(), want)
			}
		})
	}
}

// A wait plans again only for a new commit, and not soon after a failure.
func TestConflictPlans(t *testing.T) {
	f := newConflicting(t, false)
	cfg := f.loaded()
	_, token, err := connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// ask returns the answer and the number of requests for it.
	ask := func(cfg *config.Config) (bool, int64) {
		before := f.requests.Load()
		found := planConflict(t.Context(), cfg, cfg.Repositories[0], 1, f.head, f.handle, token)
		return found, f.requests.Load() - before
	}
	found, first := ask(cfg)
	again, second := ask(cfg)
	if found || again || second == 0 || second >= first {
		t.Errorf("%v with %d requests, then %v with %d", found, first, again, second)
	}
	f.advance("a.txt", "theirs\n")
	if found, _ := ask(cfg); !found {
		t.Error("the new target is not planned")
	}
	f.advance("a.txt", "theirs again\n")
	f.refuseFetch = true
	if found, n := ask(cfg); found || n == 0 {
		t.Errorf("%v with %d requests after a failed fetch", found, n)
	}
	f.refuseFetch = false
	if found, n := ask(cfg); found || n != 0 {
		t.Errorf("%v with %d requests in the pause", found, n)
	}
	lastPlan.failed = time.Now().Add(-planPause)
	if found, _ := ask(cfg); !found {
		t.Error("no plan after the pause")
	}
}

// A forge that does not answer cannot take the time of the last read of a wait.
func TestConflictTimeLimit(t *testing.T) {
	old := tipLimit
	t.Cleanup(func() { tipLimit = old })
	tipLimit = 2 * time.Second
	f := newConflicting(t, true)
	f.hangFetch.Store(true)
	start := time.Now()
	want(t, f.ask("one", "wait_event", `{"pull_request":1,"after":0,"timeout_ms":10,"until":"settled"}`), `"event":"timeout"`)
	if took := time.Since(start); f.hung.Load() != 1 || took > 9*time.Second {
		t.Errorf("%d fetches in %v", f.hung.Load(), took)
	}
}
