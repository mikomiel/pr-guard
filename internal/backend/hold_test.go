//go:build linux || darwin

package backend

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// holding is a published workspace on a server that also has one label.
type holding struct {
	*publishing
	head     string
	on       bool
	events   []map[string]any // of the label and the comments, the oldest first
	comments []string
	writes   []string
	// lose names a write whose reply is dropped, after its effect. ignore names
	// one that does not arrive.
	lose, ignore string
	result       string // of the required check
	noLabel      bool   // the repository does not have it
	conflict     bool   // Forgejo does not call the pull request mergeable
	draft        bool
}

const (
	holdLabel  = "hold"
	botAccount = 1
	person     = 2
)

func newHolding(t *testing.T) *holding {
	t.Helper()
	return initHolding(newPublishing(t))
}

func newParallelHolding(t *testing.T) *holding {
	t.Helper()
	return initHolding(newParallelPublishing(t))
}

func initHolding(pub *publishing) *holding {
	f := &holding{publishing: pub, result: "success"}
	f.configuration = strings.Replace(f.configuration, "[forge]\n", "[forge]\nhold_label = \""+holdLabel+"\"\n", 1) +
		"required_checks = [\"test\"]\n"
	f.published(f.publish("one", f.request()))
	f.head = f.remote()
	f.more = f.serve
	return f
}

func (f *holding) event(user int, kind, body string) {
	row := map[string]any{"id": len(f.events) + 1, "type": kind, "body": body, "user": map[string]any{"id": user}}
	if kind == "label" {
		row["label"] = map[string]any{"id": 5}
	}
	f.events = append(f.events, row)
}

// label puts the label on or takes it off, as user.
func (f *holding) label(user int, on bool) {
	if f.on == on {
		return
	}
	f.on = on
	body := ""
	if on {
		body = "1"
	}
	f.event(user, "label", body)
}

// write makes the effect of one write and drops what the test says.
func (f *holding) write(name string, status int, effect func()) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		f.writes = append(f.writes, name)
		if f.ignore == name {
			f.ignore = ""
			panic(http.ErrAbortHandler)
		}
		effect()
		if f.lose == name {
			f.lose = ""
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(status)
	}
}

func (f *holding) serve(w http.ResponseWriter, r *http.Request, path string) bool {
	on := []any{}
	if f.on {
		on = append(on, map[string]any{"id": 5, "name": holdLabel, "exclusive": false})
	}
	count := func(n int) { w.Header().Set("X-Total-Count", strconv.Itoa(n)) }
	var answer any
	switch {
	case path == "labels" && f.noLabel:
		count(0)
		answer = []any{}
	case path == "labels":
		count(1)
		answer = []any{map[string]any{"id": 5, "name": holdLabel, "exclusive": false}}
	case path == "issues/1/timeline":
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if page < 1 || limit < 1 {
			count(len(f.events))
			answer = f.events
			break
		}
		from := (page - 1) * limit
		if from >= len(f.events) {
			count(0)
			answer = []any{}
			break
		}
		slice := f.events[from:min(from+limit, len(f.events))]
		count(len(slice))
		answer = slice
	case path == "issues/1/labels" && r.Method == http.MethodGet:
		answer = on
	case path == "issues/1/labels":
		f.write("add", http.StatusOK, func() { f.label(botAccount, true) })(w)
		return true
	case r.Method == http.MethodDelete && path == "issues/1/labels/"+holdLabel:
		f.write("remove", http.StatusNoContent, func() { f.label(botAccount, false) })(w)
		return true
	case r.Method == http.MethodPost && path == "issues/1/comments":
		var in map[string]string
		raw, _ := io.ReadAll(r.Body)
		if json.Unmarshal(raw, &in) != nil {
			f.t.Error("comment:", string(raw))
		}
		f.write("comment", http.StatusCreated, func() {
			f.comments = append(f.comments, in["body"])
			f.event(botAccount, "comment", in["body"])
		})(w)
		answer = map[string]any{"id": len(f.comments)}
		json.NewEncoder(w).Encode(answer)
		return true
	case strings.HasPrefix(path, "issues/comments/"):
		n, _ := strconv.Atoi(strings.TrimPrefix(path, "issues/comments/"))
		answer = map[string]any{"id": n, "body": f.comments[n-1]}
	case path == "statuses/"+f.head:
		count(1)
		answer = []any{map[string]any{"id": 1, "context": "test", "status": f.result, "description": "",
			"target_url": "", "creator": nil}}
	case path == "pulls/1/reviews":
		count(0)
		answer = []any{}
	case path == "pulls/1":
		entry := f.entry(0)
		entry["mergeable"], entry["draft"] = !f.conflict, f.draft
		answer = entry
	case path == "git/refs/pull/1/head":
		answer = []any{map[string]any{"ref": "refs/pull/1/head", "object": map[string]any{"sha": f.head}}}
	default:
		return false
	}
	json.NewEncoder(w).Encode(answer)
	return true
}

func (f *holding) ask(session, operation, arguments string) string {
	f.t.Helper()
	got := f.call(f.loaded(), session, operation, arguments)
	if strings.Contains(got, writeMarker) || strings.Contains(got, f.root) || strings.Contains(got, f.url) {
		f.t.Error("the reply shows too much:", got)
	}
	return got
}

func (f *holding) hold(reason string) string {
	f.t.Helper()
	if reason != "" {
		reason = `,"reason":"` + reason + `"`
	}
	return f.ask("one", "hold", `{"handle":"`+f.handle+`","head":"`+f.head+`"`+reason+`}`)
}

func (f *holding) release(id string) string {
	f.t.Helper()
	return f.ask("one", "release_hold", `{"handle":"`+f.handle+`","head":"`+f.head+`","hold":`+id+`}`)
}

func (f *holding) state() string {
	f.t.Helper()
	return f.ask("one", "workflow_status", `{"pull_request":1}`)
}

func holdID(t *testing.T, got string) string {
	t.Helper()
	found := regexp.MustCompile(`"hold":([0-9]+)`).FindStringSubmatch(got)
	if found == nil {
		t.Fatal("no hold:", got)
	}
	return found[1]
}

func (f *holding) done(on bool, writes ...string) {
	f.t.Helper()
	if f.on != on || !slices.Equal(f.writes, writes) {
		f.t.Fatalf("label %v, writes %q; want %v, %q", f.on, f.writes, on, writes)
	}
}

func TestHold(t *testing.T) {
	t.Parallel()
	f := newParallelHolding(t)
	want(t, f.state(), `"next_step":"ask_maintainer"`)
	f.setLease(f.handle, -1)
	got := f.hold("Wait for the release.")
	want(t, got, `"outcome":"ok"`, `"repository":"sample"`, `"pull_request":1`, `"head":"`+f.head+`"`)
	id := holdID(t, got)
	if len(f.comments) != 1 || !strings.HasSuffix(f.comments[0], "Reason: Wait for the release.") {
		t.Fatalf("comments %q", f.comments)
	}
	want(t, f.call(f.loaded(), "two", "claim", `{"handle":"`+f.handle+`"}`), `"held"`) // The lease is new.
	if again := holdID(t, f.hold("Another reason.")); again != id {
		t.Error("a second hold", again)
	}
	// The new reason of a repeat is ignored, so no scan judges it.
	scanned := f.configuration
	if again := holdID(t, f.hold("a secret")); again != id {
		t.Error("a second hold", again)
	}
	f.configuration = strings.Replace(scanned, "secret_scan = \"scan\"\n", "", 1)
	if again := holdID(t, f.hold("Wait for the release.")); again != id {
		t.Error("a second hold", again)
	}
	f.configuration = scanned
	f.done(true, "comment", "add")
	want(t, f.state(), `"next_step":"release_hold"`)
	// Without the key, the record holds nothing and nothing is read for it.
	with := f.configuration
	f.configuration = strings.Replace(with, "hold_label = ", "# ", 1)
	want(t, f.state(), `"next_step":"ask_maintainer"`)
	f.configuration = with
	want(t, f.ask("one", "wait_event", `{"pull_request":1,"after":0,"timeout_ms":1000,"until":"settled"}`), `"event":"settled"`)
	want(t, f.release("1"), `"refused","reason":"not_found","field":"hold"`)
	want(t, f.release(id), `"outcome":"ok"`, `"remaining":"none"`, `"hold":`+id)
	want(t, f.release(id), `"not_found","field":"hold"`)
	f.done(false, "comment", "add", "remove")
	want(t, f.state(), `"next_step":"ask_maintainer"`)

	// A label of a person is the hold of another owner. It stays.
	f.label(person, true)
	want(t, f.state(), `"next_step":"ask_maintainer"`)
	id = holdID(t, f.hold(""))
	want(t, f.state(), `"next_step":"release_hold"`)
	want(t, f.release(id), `"outcome":"ok"`, `"remaining":"other"`)
	want(t, f.state(), `"next_step":"ask_maintainer"`)
	f.done(true, "comment", "add", "remove", "comment")
}

// Each dropped reply and repeated request leaves one hold and no other write
// than the hold, its label and its reason.
func TestHoldDroppedReplies(t *testing.T) {
	t.Parallel()
	f := newParallelHolding(t)
	f.lose = "comment"
	id := holdID(t, f.hold(""))
	f.done(true, "comment", "add")
	f.lose = "remove"
	want(t, f.release(id), `"outcome":"ok"`, `"remaining":"none"`)

	f.writes, f.lose = nil, "add"
	id = holdID(t, f.hold(""))
	if holdID(t, f.hold("")) != id {
		t.Error("a second hold")
	}
	f.done(true, "comment", "add")
	f.ignore = "remove"
	want(t, f.release(id), `"outcome":"uncertain"`, `"remaining":"self"`)
	want(t, f.release(id), `"outcome":"ok"`, `"remaining":"none"`)
	f.done(false, "comment", "add", "remove", "remove")

	// The reason did not arrive, so the hold is not confirmed. The label stays.
	f.writes, f.ignore = nil, "comment"
	got := f.hold("Wait.")
	want(t, got, `"outcome":"uncertain"`)
	id = holdID(t, got)
	f.done(true, "comment", "add")
	if len(f.comments) != 2 {
		t.Fatalf("comments %q", f.comments)
	}
	want(t, f.hold("Wait."), `"outcome":"ok"`, `"hold":`+id)
	f.done(true, "comment", "add", "comment")

	// A step above release_hold does not depend on the history.
	history := f.events
	f.events, f.result = nil, "failure"
	want(t, f.state(), `"next_step":"fix_checks"`)
	want(t, f.ask("one", "wait_event", `{"pull_request":1,"after":0,"timeout_ms":1000,"until":"settled"}`), `"event":"settled"`)
	f.events, f.result = history, "success"

	// History that cannot be read: the hold is assumed.
	f.writes, f.events = nil, f.events[:0]
	want(t, f.release(id), `"refused","reason":"backend_unavailable"`, "assume one")
	if got := f.state(); strings.Contains(got, `"next_step"`) {
		t.Error(got)
	}
	f.done(true)
}

func TestHoldRefused(t *testing.T) {
	t.Parallel()
	f := newParallelHolding(t)
	good := f.configuration
	refused := func(got string, parts ...string) {
		t.Helper()
		want(t, got, append(parts, `"outcome":"refused"`)...)
		f.done(false)
	}
	args := func(head string) string { return `{"handle":"` + f.handle + `","head":"` + head + `"}` }
	refused(f.ask("two", "hold", args(f.head)), `"not_holder"`)
	refused(f.ask("", "hold", args(f.head)), `"backend_unavailable"`)
	refused(f.ask("one", "hold", `{"handle":"work-none","head":"`+f.head+`"}`), `"unknown_workspace"`)
	f.configuration = strings.Replace(good, `principal = "agent"`, `principal = "other"`, 1)
	refused(f.ask("one", "hold", args(f.head)), `"unknown_workspace"`)
	for old, new := range map[string]string{"hold_label = ": "# ", "write_token = ": "# "} {
		f.configuration = strings.Replace(good, old, new, 1)
		refused(f.hold(""), `"backend_unavailable"`)
		refused(f.release("1"), `"backend_unavailable"`)
	}
	// A reason is posted, so it needs the choice about the secret scan.
	f.configuration = strings.Replace(good, "secret_scan = \"scan\"\n", "", 1)
	refused(f.hold("Wait."), `"backend_unavailable"`, "no secret_scan")
	f.configuration = good
	f.noLabel = true
	for _, got := range []string{f.hold("Wait."), f.release("1")} {
		refused(got, `"backend_unavailable"`, `The repository has no label \"hold\". The operator must create it.`)
	}
	f.noLabel = false
	refused(f.hold("a secret"), `"requirements_not_met"`, "refused reason")
	other := args(strings.Repeat("1", 40))
	refused(f.ask("one", "hold", other), `"stale_revision","field":"head"`)

	pulls := f.pulls
	f.pulls = nil
	// The branch decides first: no pull request is at that commit either.
	refused(f.ask("one", "hold", other), `"stale_revision","field":"head"`)
	refused(f.hold(""), `"not_found","field":"handle"`)
	f.pulls = []fakePull{pulls[0], pulls[0]}
	refused(f.hold(""), `"ambiguous_match","field":"handle"`)
	closed := pulls[0]
	closed.closed, closed.head = true, f.head
	f.pulls = []fakePull{closed}
	f.git("-C", f.dir, "push", "--quiet", filepath.Join(f.root, "owner/name.git"), "HEAD:refs/heads/"+f.handle)
	refused(f.hold(""), `"pull_request_closed","field":"handle"`)
	f.pulls = pulls

	// Every write without a confirmed end stops a hold: a publication, and the
	// merge or the push of a refresh.
	merge := map[string]any{"head": f.head, "commit": f.head, "base": f.head}
	for key, value := range map[string]any{"unresolved": true, "merge": merge, "unpushed": f.head} {
		var before any
		f.fixture.edit(f.handle, func(data map[string]any) { before, data[key] = data[key], value })
		refused(f.hold(""), `"unresolved"`)
		refused(f.release("1"), `"unresolved"`)
		f.fixture.edit(f.handle, func(data map[string]any) {
			if data[key] = before; before == nil {
				delete(data, key)
			}
		})
	}
}
