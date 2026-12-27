//go:build linux || darwin

package backend

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// losePush lets the server take the next push and drops the reply. The read that
// confirms the push fails too. The returned function ends both.
func (f *publishing) losePush() func() {
	f.receive = func(take http.Handler, _ http.ResponseWriter, r *http.Request) {
		f.hideBranch.Store(true)
		take.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	}
	return func() {
		f.receive = nil
		f.hideBranch.Store(false)
	}
}

// stopPush ends the call of the session "one" while its push runs, after the
// server has taken the push if took is set. It returns the reply.
func (f *publishing) stopPush(took bool, operation, arguments string) string {
	f.t.Helper()
	ctx, end := context.WithCancel(context.Background())
	defer end()
	var stopped time.Time
	f.receive = func(take http.Handler, _ http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		if took {
			request.Body = io.NopCloser(bytes.NewReader(raw))
			take.ServeHTTP(httptest.NewRecorder(), request)
		}
		stopped = time.Now()
		end()
		select { // Git is stopped.
		case <-request.Context().Done():
		case <-time.After(10 * time.Second):
			f.t.Error("the push still runs")
		}
		panic(http.ErrAbortHandler)
	}
	defer func() { f.receive = nil }()
	var out bytes.Buffer
	err := Serve(f.loaded(), strings.NewReader(`{"version":1,"session":"one","operation":"`+operation+`","arguments":`+
		arguments+`}`), &out, func() (context.Context, context.CancelFunc) { return ctx, end })
	if err != nil {
		f.t.Fatal(err)
	}
	if late := time.Since(stopped); late >= 2*time.Second {
		f.t.Errorf("ended %v after the stop", late)
	}
	return out.String()
}

// The server takes the push of a refresh, but nothing confirms it.
func TestRefreshLostPush(t *testing.T) {
	f := publishedOnce(t)
	f.advance("n.txt", "new\n")
	restore := f.losePush()
	got := f.refresh(`"outcome":"uncertain"`, `"state":"updated"`)
	head := f.head()
	want(t, got, `"head":"`+head+`"`)
	if f.remote() != head || f.pushes != 2 {
		t.Error(f.remote(), f.pushes)
	}
	want(t, f.lanes(), `"unresolved":true`)
	restore()
	f.refresh(`"outcome":"ok"`, `"state":"current"`, `"head":"`+head+`"`)
	if f.head() != head || f.remote() != head || f.pushes != 2 {
		t.Error(f.head(), f.remote(), f.pushes)
	}
	want(t, f.lanes(), `"unresolved":false`)
}

// A repeat sends the push only if the server did not take it.
func TestRefreshStoppedDuringPush(t *testing.T) {
	for _, took := range []bool{false, true} {
		t.Run(strconv.FormatBool(took), func(t *testing.T) {
			f := publishedOnce(t)
			published := f.remote()
			f.advance("n.txt", "new\n")
			got := f.stopPush(took, "refresh", `{"handle":"`+f.handle+`"}`)
			head := f.head()
			want(t, got, `"outcome":"uncertain"`, `"state":"updated"`, `"head":"`+head+`"`)
			remote, state, pushes := published, "updated", 3
			if took {
				remote, state, pushes = head, "current", 2
			}
			if f.pushes != 2 || f.remote() != remote {
				t.Error(f.pushes, f.remote())
			}
			want(t, f.lanes(), `"unresolved":true`)
			f.refresh(`"outcome":"ok"`, `"state":"`+state+`"`, `"head":"`+head+`"`)
			if f.head() != head || f.remote() != head || f.pushes != pushes {
				t.Error(f.head(), f.remote(), f.pushes)
			}
			want(t, f.lanes(), `"unresolved":false`)
		})
	}
}

// Without a remote branch, a lost reply leaves nothing to do.
func TestRefreshLostReplyWithoutBranch(t *testing.T) {
	f := newPublishing(t)
	target := f.advance("n.txt", "new\n")
	f.interrupt("merged", func() { f.refresh() })
	if f.head() != target {
		t.Fatal("HEAD did not move:", f.head())
	}
	f.refresh(`"outcome":"ok"`, `"state":"current"`, `"head":"`+target+`"`)
	if f.head() != target || f.content("a.txt") != "content\n" || f.remote() != "" || f.pushes != 0 || len(f.pulls) != 0 {
		t.Error(f.head(), f.remote(), f.pushes, len(f.pulls))
	}
	want(t, f.lanes(), `"unresolved":false`, `"base":"`+target+`"`)
}

// After an uncertain completion, the client calls refresh, as the reply of the
// tool says.
func TestResolveLostPush(t *testing.T) {
	f, target := conflicting(t)
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	restore := f.losePush()
	got := f.complete(nil, `"outcome":"uncertain"`, `"state":"updated"`)
	merged := f.head()
	want(t, got, `"head":"`+merged+`"`)
	if f.remote() != merged || f.pushes != 2 {
		t.Error(f.remote(), f.pushes)
	}
	want(t, f.lanes(), `"unresolved":true`)
	restore()
	f.refresh(`"outcome":"ok"`, `"state":"current"`, `"head":"`+merged+`"`)
	if f.head() != merged || f.remote() != merged || f.pushes != 2 || f.content("a.txt") != "both\n" {
		t.Error(f.head(), f.remote(), f.pushes, f.content("a.txt"))
	}
	want(t, f.lanes(), `"unresolved":false`, `"base":"`+target+`"`)
}
