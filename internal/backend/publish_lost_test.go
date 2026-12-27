//go:build linux || darwin

package backend

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	jsonv2 "encoding/json/v2"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// The forge creates the pull request without its description, and the client
// publishes again.
func TestPublishLostDescription(t *testing.T) {
	for _, test := range []struct {
		name         string
		apply, reply bool
		body         string
	}{
		{"answered", true, true, "Because."},
		{"reply lost", true, false, "Because."},
		// Nothing proves later that the empty text is not one of a person.
		{"request lost", false, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPublishing(t)
			edits := 0
			f.blankCreate = true
			f.edit = func(apply func(), w http.ResponseWriter) {
				edits++
				if test.apply {
					apply()
				}
				if !test.reply {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(http.StatusCreated)
			}
			r := f.request()
			outcome := `"outcome":"ok"`
			if !test.reply {
				outcome = `"outcome":"uncertain"`
			}
			want(t, f.publish("one", r), outcome, `"commit":"`+f.remote()+`"`)
			f.published(f.publish("one", r))
			if body := f.pulls[0].body; body != test.body || edits != 1 {
				t.Errorf("description %q, edits %d", body, edits)
			}
		})
	}
}

// The server takes the push, its reply is lost and the read after it fails.
func TestPublishLostPushReply(t *testing.T) {
	for name, repeat := range map[string]func(contract.PublishRequest) contract.PublishRequest{
		"same request": func(r contract.PublishRequest) contract.PublishRequest { return r },
		"empty paths":  finishing,
	} {
		t.Run(name, func(t *testing.T) {
			f := newPublishing(t)
			f.receive = func(take http.Handler, _ http.ResponseWriter, request *http.Request) {
				take.ServeHTTP(httptest.NewRecorder(), request)
				f.hideBranch.Store(true)
				panic(http.ErrAbortHandler)
			}
			r := f.request()
			got := f.publish("one", r)
			head := f.out("-C", f.dir, "rev-parse", "HEAD")
			want(t, got, `"outcome":"uncertain"`, `"commit":"`+head+`"`)
			if strings.Contains(got, `"remote_tip"`) || f.remote() != head || len(f.pulls) != 0 {
				t.Error(got, f.remote(), f.pulls)
			}
			want(t, f.lanes(), `"unresolved":true`)
			f.receive = nil
			f.hideBranch.Store(false)
			f.published(f.publish("one", repeat(r)))
		})
	}
}

// The reply of the create call is lost, and no read finds the pull request.
func TestPublishLostCreateUnproven(t *testing.T) {
	for name, applied := range map[string]bool{"request lost": false, "list unreadable": true} {
		t.Run(name, func(t *testing.T) {
			f := newPublishing(t)
			creates := 0
			f.loseCreate = applied
			f.more = func(_ http.ResponseWriter, r *http.Request, path string) bool {
				if r.Method != http.MethodPost || path != "pulls" {
					return false
				}
				creates++
				if applied {
					f.refuseList = true
				} else if creates == 1 {
					panic(http.ErrAbortHandler)
				}
				return false
			}
			r := f.request()
			got := f.publish("one", r)
			head := f.out("-C", f.dir, "rev-parse", "HEAD")
			want(t, got, `"outcome":"uncertain"`, `"commit":"`+head+`"`, `"remote_tip":"`+head+`"`)
			if opened := len(f.pulls) == 1; opened != applied || creates != 1 {
				t.Error(f.pulls, creates)
			}
			f.loseCreate, f.refuseList = false, false
			f.published(f.publish("one", r))
			// Only a pull request that the server does not have is asked for again.
			if asked := map[bool]int{false: 2, true: 1}[applied]; creates != asked {
				t.Error("create calls:", creates)
			}
		})
	}
}

// A stop of the backend process ends the call while the push runs. Nothing is
// read after it: the adapter kills the process 2 seconds after SIGTERM.
func TestPublishStoppedDuringPush(t *testing.T) {
	for _, took := range []bool{false, true} {
		t.Run(strconv.FormatBool(took), func(t *testing.T) {
			f := newPublishing(t)
			r := f.request()
			ctx, end := context.WithCancel(context.Background())
			defer end()
			var stopped time.Time
			f.receive = func(take http.Handler, w http.ResponseWriter, request *http.Request) {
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
					t.Error("the push still runs")
				}
				panic(http.ErrAbortHandler)
			}
			arguments, err := jsonv2.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = Serve(f.loaded(), strings.NewReader(`{"version":1,"session":"one","operation":"publish","arguments":`+
				string(arguments)+`}`), &out, func() (context.Context, context.CancelFunc) { return ctx, end })
			if err != nil {
				t.Fatal(err)
			}
			if late := time.Since(stopped); late >= 2*time.Second {
				t.Errorf("ended %v after the stop", late)
			}
			head := f.out("-C", f.dir, "rev-parse", "HEAD")
			want(t, out.String(), `"outcome":"uncertain"`, `"commit":"`+head+`"`)
			// Nothing repeats the push or opens the pull request by itself.
			if f.pushes != 1 || len(f.pulls) != 0 || (f.remote() == head) != took {
				t.Error(f.pushes, f.pulls, f.remote())
			}
			want(t, f.lanes(), `"unresolved":true`)
			f.receive = nil
			if !took {
				f.pushes = 0
			}
			f.published(f.publish("one", finishing(r)))
		})
	}
}

// A running publication holds the workspace, and the lease starts when it ends.
func TestPublishHoldsWorkspace(t *testing.T) {
	f := newPublishing(t)
	r := f.request()
	arg := `{"handle":"` + f.handle + `"}`
	other := f.loaded()
	other.Principal = "second"
	f.setLease(f.handle, -1) // An ended lease does not stop the holder.
	during := 0
	publishStep = func(name string) {
		if name != "committed" {
			return
		}
		during++
		for _, got := range []string{
			call(t, f.loaded(), "one", "claim", arg), call(t, f.loaded(), "two", "claim", arg),
			f.publish("one", r), f.publish("two", r),
		} {
			if got != busy {
				t.Error("during a publication:", got)
			}
		}
		// A release skips the running write.
		if got := call(t, f.loaded(), "one", "release", `{}`); got != done {
			t.Error(got)
		}
		want(t, f.lanes(), `"holder":"self"`)
	}
	f.published(f.publish("one", r))
	if during != 1 || f.leaseEnd(f.handle).Before(time.Now().Add(29*time.Minute)) {
		t.Error("steps", during, "lease", f.leaseEnd(f.handle))
	}
	if got := call(t, f.loaded(), "two", "claim", arg); got != held {
		t.Error(got)
	}

	record := filepath.Join(f.state, "workspaces", f.handle+".json")
	sound := f.read(record)
	var out bytes.Buffer
	raw, err := jsonv2.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := Serve(other, strings.NewReader(`{"version":1,"session":"one","operation":"publish","arguments":`+string(raw)+`}`),
		&out, watch); err != nil || strings.TrimSuffix(out.String(), "\n") != unknown || f.read(record) != sound {
		t.Error("another principal:", out.String(), err)
	}
	call(t, f.loaded(), "one", "release", `{}`)
	want(t, f.publish("one", r), `"not_holder"`)
	want(t, call(t, f.loaded(), "two", "claim", arg), `"taken_over":true`)
	want(t, f.publish("one", r), `"not_holder"`)
}

// Empty paths do not push a recorded commit over another one.
func TestPublishFinishDiverged(t *testing.T) {
	f := newPublishing(t)
	r := f.request()
	f.stop("committed", r)
	tip := f.moveBranch(f.base)
	next := finishing(r)
	next.ExpectedTip, next.Snapshot = tip, f.snapshot(tip)
	want(t, f.publish("one", next), `"requirements_not_met"`, "does not contain the expected tip")
	if f.remote() != tip || f.pushes != 0 || len(f.pulls) != 0 {
		t.Error(f.remote(), f.pushes, f.pulls)
	}
}

func (f *publishing) read(path string) string {
	f.t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(raw)
}
