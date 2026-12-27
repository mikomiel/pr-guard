//go:build linux || darwin

package backend

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// created expects what the record says about who made the remote branch.
func (f *publishing) created(want bool) {
	f.t.Helper()
	f.fixture.edit(f.handle, func(record map[string]any) {
		if got, found := record["branch_created"]; found != want || want && got != true {
			f.t.Errorf("branch_created is %v, want %v", got, want)
		}
	})
}

func TestBranchCreated(t *testing.T) {
	f := newPublishing(t)
	f.created(false)
	f.published(f.publish("one", f.request()))
	f.created(true)
	// It stays after a second publication and a refresh.
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	want(t, f.publish("one", f.request()), `"outcome":"ok"`)
	f.created(true)
	f.advance("n.txt", "new\n")
	f.refresh(`"outcome":"ok"`, `"state":"updated"`)
	f.created(true)
}

// Neither a later publication nor a refresh proves it for an older record.
func TestBranchCreatedOldRecord(t *testing.T) {
	f := publishedOnce(t)
	f.fixture.edit(f.handle, func(record map[string]any) { delete(record, "branch_created") })
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	want(t, f.publish("one", f.request()), `"outcome":"ok"`)
	f.created(false)
	f.advance("n.txt", "new\n")
	f.refresh(`"outcome":"ok"`, `"state":"updated"`)
	if f.pushes != 3 {
		t.Error("pushes", f.pushes)
	}
	f.created(false)
}

func TestBranchCreatedByAnother(t *testing.T) {
	f := newPublishing(t)
	f.git("-C", "owner/name.git", "update-ref", "refs/heads/"+f.handle, f.base)
	f.published(f.publish("one", f.request()))
	f.created(false)
}

// A push that did not arrive proves nothing, and the one that finishes it does.
func TestBranchCreatedByFinish(t *testing.T) {
	f := newPublishing(t)
	r := f.request()
	f.refusePush = true
	want(t, f.publish("one", r), `"outcome":"uncertain"`)
	f.created(false)
	f.refusePush = false
	f.published(f.publish("one", finishing(r)))
	f.created(true)
}

// The server confirmed the push, and only the read after it failed.
func TestBranchCreatedReadFails(t *testing.T) {
	f := newPublishing(t)
	r := f.request()
	f.receive = func(take http.Handler, w http.ResponseWriter, request *http.Request) {
		take.ServeHTTP(w, request)
		f.hideBranch.Store(true)
	}
	want(t, f.publish("one", r), `"outcome":"uncertain"`)
	want(t, f.lanes(), `"unresolved":true`)
	f.created(true)
	f.hideBranch.Store(false)
	want(t, call(t, f.loaded(), "one", "claim", `{"handle":"`+f.handle+`"}`), `"unresolved":false`)
	f.created(true)
	f.published(f.publish("one", finishing(r)))
	f.created(true)
}

// The branch has the recorded commit, but without the reply of the server another
// push, by hand from the workspace, can have made it.
func TestBranchCreatedReplyLost(t *testing.T) {
	for _, settle := range []string{"publish", "claim", "refresh"} {
		t.Run(settle, func(t *testing.T) {
			f := newPublishing(t)
			r := f.request()
			f.receive = func(take http.Handler, _ http.ResponseWriter, request *http.Request) {
				take.ServeHTTP(httptest.NewRecorder(), request)
				f.hideBranch.Store(true)
				panic(http.ErrAbortHandler)
			}
			want(t, f.publish("one", r), `"outcome":"uncertain"`)
			want(t, f.lanes(), `"unresolved":true`)
			f.created(false)
			f.hideBranch.Store(false)
			switch settle {
			case "publish":
				f.published(f.publish("one", finishing(r)))
			case "claim":
				want(t, call(t, f.loaded(), "one", "claim", `{"handle":"`+f.handle+`"}`), `"unresolved":false`)
			case "refresh": // It settles, and then the pull request is missing.
				f.refresh(`"outcome":"refused"`)
			}
			want(t, f.lanes(), `"unresolved":false`)
			if f.remote() != f.head() {
				t.Error("the branch is at", f.remote())
			}
			f.created(false)
		})
	}
}
