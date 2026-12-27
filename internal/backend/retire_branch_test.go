//go:build linux || darwin

package backend

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// landed is a workspace with squashed work, whose branch retire may delete.
func landed(t *testing.T) *publishing {
	f := newPublishing(t)
	f.configuration += "delete_landed_branch = true\n"
	f.published(f.publish("one", f.request()))
	f.pulls[0].closed, f.pulls[0].head, f.pushes = true, f.remote(), 0
	f.advance("a.txt", "content\n")
	return f
}

func TestRetireLandedBranch(t *testing.T) {
	// at runs act at read n of the pull requests into the branch. false fails the read.
	at := func(n int, act func(f *publishing) bool) func(*publishing) {
		return func(f *publishing) {
			f.more = func(w http.ResponseWriter, r *http.Request, _ string) bool {
				if r.URL.Query().Get("base") != f.handle {
					return false
				}
				if n--; n != 0 || act(f) {
					return false
				}
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
		}
	}
	add := func(f *publishing, p fakePull) bool { f.pulls = append(f.pulls, p); return true }
	into := func(f *publishing) bool { return add(f, fakePull{branch: "other", head: f.base, base: f.handle}) }
	from := func(f *publishing) bool { return add(f, fakePull{branch: f.handle, base: "release"}) }
	unread := func(*publishing) bool { return false }
	type row struct {
		arrange func(f *publishing)
		first   string // What the first request answers if a repeat is needed.
		result  string // "deleted", "stays" or "kept", which also names it.
		pushes  int
	}
	// Each acts between the request that removed the files and its repeat.
	between := map[string]func(f *publishing){
		"changed again before the repeat": func(f *publishing) { f.advance("a.txt", "other\n") },
		"rewritten before the repeat":     func(f *publishing) { f.git("-C", "owner/name.git", "update-ref", "refs/heads/main", f.base) },
	}
	tests := map[string]row{
		"squashed": {func(*publishing) {}, "", "deleted", 1},
		"merged":   {func(f *publishing) { f.git("-C", "owner/name.git", "update-ref", "refs/heads/main", f.remote()) }, "", "deleted", 1},
		"off":      {func(f *publishing) { f.configuration = strings.Replace(f.configuration, "= true", "= false", 1) }, "", "stays", 0},
		"perhaps made by another client": {func(f *publishing) {
			f.fixture.edit(f.handle, func(record map[string]any) { delete(record, "branch_created") })
		}, "", "stays", 0},
		"no commits of its own":       {func(f *publishing) { f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle, f.base) }, "", "stays", 0},
		"changed again in the target": {func(f *publishing) { f.advance("a.txt", "other\n") }, "", "kept", 0},
		"moves after the proof":       {at(1, func(f *publishing) bool { f.moveBranch(f.remote()); return true }), "", "kept", 0},
		"a late pull request into it": {at(2, into), "", "stays", 0},
		"a late pull request from it": {at(1, from), "", "stays", 0},
		// The tip has landed, but only the branch has the commit of the workspace.
		"needed for an earlier commit": {func(f *publishing) {
			f.advance("a.txt", "new\n")
			tip := f.out("-C", "owner/name.git", "-c", "user.name=a", "-c", "user.email=a@example.com",
				"commit-tree", "-p", f.remote(), "-m", "more", "main^{tree}")
			f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle, tip)
		}, "", "kept", 0},
		"the server refuses":         {func(f *publishing) { f.git("-C", "owner/name.git", "config", "receive.denyDeletes", "true") }, "", "stays", 1},
		"no list before the removal": {at(1, unread), `"backend_unavailable"`, "deleted", 1},
		"no list before the delete":  {at(2, unread), `"uncertain"`, "deleted", 1},
		"lost reply": {func(f *publishing) {
			f.receive = func(take http.Handler, _ http.ResponseWriter, r *http.Request) {
				if _, err := os.Lstat(f.dir); err == nil {
					f.t.Error("deleted before the files")
				}
				take.ServeHTTP(httptest.NewRecorder(), r)
				f.hideBranch.Store(true)
				panic(http.ErrAbortHandler)
			}
		}, `"uncertain"`, "deleted", 1},
	}
	for name := range between {
		tests[name] = row{at(2, unread), `"uncertain"`, "kept", 0}
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f, kept := landed(t), ""
			test.arrange(f)
			got := f.retire("one")
			if test.first != "" {
				want(t, got, test.first)
				want(t, f.lanes(), f.handle)
				f.more, f.receive = nil, nil
				f.hideBranch.Store(false)
				if act := between[name]; act != nil {
					act(f)
				}
				got = f.retire("one")
			}
			if test.result == "kept" {
				kept = `{"kind":"branch","name":"` + f.handle + `"}`
			}
			f.removed(got, kept)
			if deleted := f.remote() == ""; deleted != (test.result == "deleted") || f.pushes != test.pushes {
				t.Error("deleted:", deleted, "pushes:", f.pushes)
			}
		})
	}
}

// discard gives up the files, never a branch with work that has not landed.
func TestRetireLandedBranchDiscard(t *testing.T) {
	f := landed(t)
	f.advance("a.txt", "other\n")
	f.put(f.dir+"/b.txt", "more\n")
	want(t, f.discard(f.confirmed()), `"outcome":"ok"`, `"kind":"archive"`, `{"kind":"branch","name":"`+f.handle+`"}`)
	if f.remote() == "" {
		t.Error("deleted")
	}
}
