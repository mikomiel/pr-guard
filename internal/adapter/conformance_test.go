//go:build unix

package adapter

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

var (
	backendPath = flag.String("backend", "", "absolute path of the program that TestConformance checks instead of the example")
	backendRepo = flag.String("repository", "", "repository that the program can read")
	backendPull = flag.Int64("pull-request", 0, "pull request in that repository")
	backendBase = flag.String("base", "", "current tip of that repository. With it, the test creates a workspace")
)

// TestConformance checks a backend program. docs/contract.md tells its author
// how to run it. Only -base makes it create something.
func TestConformance(t *testing.T) {
	path, repo, pull, base := *backendPath, *backendRepo, *backendPull, *backendBase
	if path == "" && repo == "" && pull == 0 && base == "" {
		path, repo, pull, base = filepath.Join(t.TempDir(), "backend"), "sample", 7, "76543210fedcba9876543210fedcba9876543210"
		if out, err := exec.Command("go", "build", "-o", path, "../../examples/backend").CombinedOutput(); err != nil {
			t.Fatalf("build the example: %v\n%s", err, out)
		}
	} else if path == "" || repo == "" || pull == 0 {
		t.Fatal("-backend, -repository and -pull-request belong together, and -base needs them")
	}
	p, err := NewProgram(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	pr := fmt.Sprintf(`{"repository":%q,"pull_request":%d`, repo, pull)
	supported, single := map[string]bool{}, false
	for _, tc := range []struct{ name, op, args string }{
		{"lanes", "lanes", "{}"},
		{"status", "status", pr + "}"},
		{"publish_requirements", "publish_requirements", pr + "}"},
		{"workflow_status", "workflow_status", pr + "}"},
		{"ci_status", "ci_status", pr + "}"},
		// A program can limit timeout_ms, but must accept the minimum.
		{"wait_event", "wait_event", pr + `,"after":0,"timeout_ms":1}`},
		{"wait_event until settled", "wait_event", pr + `,"after":0,"timeout_ms":1,"until":"settled"}`},
		{"lanes of one repository", "lanes", fmt.Sprintf(`{"repository":%q}`, repo)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := askRead(t, path, tc.op, tc.args)
			if res.Reason == contract.BackendUnavailable && !supported[tc.op] {
				t.Skip("the program does not support this read")
			}
			if res.Reason == contract.InvalidValue && res.Field == "until" {
				t.Skip("the program does not support until")
			}
			if res.Outcome != contract.OK {
				t.Fatalf("got %+v, want ok", res)
			}
			supported[tc.op] = true
			switch data := res.Data.(type) {
			case contract.LaneList:
				if !slices.Contains(data.Repositories, repo) {
					t.Errorf("%q is not in %q", repo, data.Repositories)
				}
				single = single || (tc.args == "{}" && len(data.Repositories) == 1)
			case contract.Event: // The new cursor must be good for the next wait.
				// A program can support only one kind of wait.
				_, rest, _ := strings.Cut(tc.args, `"timeout_ms":1`)
				next := fmt.Sprintf(`%s,"after":%d,"timeout_ms":1%s`, pr, data.Cursor, rest)
				if res := askRead(t, path, tc.op, next); res.Outcome != contract.OK {
					t.Errorf("wait after cursor %d: got %+v, want ok", data.Cursor, res)
				}
				// A program can also limit the size of a cursor.
				res := askRead(t, path, tc.op, pr+`,"after":9007199254740991,"timeout_ms":1`+rest)
				res.Problems = nil // Allowed with every refusal.
				unknown := contract.Response{Version: 1, Outcome: contract.Refused, Reason: contract.UnknownCursor, Field: "after"}
				if *backendPath == "" && res != unknown {
					t.Errorf("the example: got %+v, want %+v", res, unknown)
				}
				if res != unknown && res != (contract.Response{Version: 1, Outcome: contract.Refused}) &&
					res != (contract.Response{Version: 1, Outcome: contract.Invalid, Reason: contract.InvalidValue, Field: "after"}) {
					t.Errorf("wait after a cursor that does not fit the head: got %+v, want refused with unknown_cursor for after or without a reason, or invalid_value for after", res)
				}
			}
			if args := strings.Replace(tc.args, fmt.Sprintf(`"repository":%q,`, repo), "", 1); single && args != tc.args {
				if res := askRead(t, path, tc.op, args); res.Outcome != contract.OK {
					t.Errorf("without repository, although only one is visible: got %+v, want ok", res)
				}
			}
			// The same read through the adapter itself.
			if res := contract.Read(t.Context(), p.Read, 1, contract.Operation(tc.op), []byte(tc.args)); res.Outcome != contract.OK {
				t.Errorf("through the adapter: got %+v, want ok", res)
			}
		})
	}
	if len(supported) == 0 && !t.Failed() {
		t.Error("the program supports no read")
	}

	for name, args := range map[string]string{
		"repository":   fmt.Sprintf(`{"repository":"pr-guard-does-not-exist","pull_request":%d}`, pull),
		"pull_request": fmt.Sprintf(`{"repository":%q,"pull_request":9007199254740991}`, repo),
	} {
		t.Run("unknown "+name, func(t *testing.T) {
			res := askRead(t, path, "status", args)
			if res.Reason == contract.BackendUnavailable && !supported["status"] {
				t.Skip("the program does not support status")
			}
			limited := name == "pull_request" && res.Reason == contract.InvalidValue
			if res.Reason != contract.NotFound && !limited || res.Field != name {
				t.Errorf("got %+v, want refused with not_found for %s", res, name)
			}
		})
	}

	for name, tc := range map[string]struct {
		version int
		op      string
	}{
		"unknown version":   {1000000, "lanes"},
		"unknown operation": {1, "pr_guard_does_not_exist"},
	} {
		t.Run(name, func(t *testing.T) {
			got := ask(t, path, tc.version, testSession, tc.op, "{}")
			want := fmt.Sprintf(`{"version":%d,"outcome":"refused","reason":"backend_unavailable"}`, tc.version)
			if !reflect.DeepEqual(jsonValue(t, got), jsonValue(t, []byte(want))) {
				t.Errorf("got %s, want %s", got, want)
			}
		})
	}

	t.Run("unknown handle", func(t *testing.T) {
		res := askSession(t, path, testSession, "preview", `{"handle":"pr-guard-does-not-exist"}`)
		if res.Reason == contract.BackendUnavailable {
			t.Skip("the program does not support preview")
		}
		supported["preview"] = true
		if res.Outcome != contract.Refused || res.Reason != contract.UnknownWorkspace {
			t.Errorf("got %+v, want refused with unknown_workspace", res)
		}
		if res := askSession(t, path, "", "preview", `{"handle":"pr-guard-does-not-exist"}`); res.Outcome != contract.Refused ||
			(res.Reason != contract.UnknownWorkspace && res.Reason != contract.BackendUnavailable) {
			t.Errorf("without a session: got %+v, want refused with unknown_workspace or backend_unavailable", res)
		}
	})
	for op, args := range map[string]string{
		"claim":        `{"handle":"pr-guard-does-not-exist"}`,
		"hold":         `{"handle":"pr-guard-does-not-exist","head":"` + exampleHead + `"}`,
		"release_hold": `{"handle":"pr-guard-does-not-exist","head":"` + exampleHead + `","hold":1}`,
		"publish": `{"handle":"pr-guard-does-not-exist","base":"` + exampleHead + `","expected_tip":"absent","snapshot":"` +
			strings.Repeat("0", 64) + `","paths":["pr-guard-does-not-exist"]}`,
		"refresh": `{"handle":"pr-guard-does-not-exist"}`,
		"resolve": `{"handle":"pr-guard-does-not-exist","step":"abort"}`,
		"retire":  `{"handle":"pr-guard-does-not-exist"}`,
	} {
		t.Run(op+" with an unknown handle", func(t *testing.T) {
			res := askSession(t, path, testSession, op, args)
			if res.Reason == contract.BackendUnavailable {
				t.Skip("the program does not support " + op)
			}
			supported[op] = true
			if res.Outcome != contract.Refused || res.Reason != contract.UnknownWorkspace {
				t.Errorf("got %+v, want refused with unknown_workspace", res)
			}
			if res := askSession(t, path, "", op, args); res.Outcome != contract.Refused || res.Reason != contract.BackendUnavailable {
				t.Errorf("without a session: got %+v, want refused with backend_unavailable", res)
			}
		})
	}
	if *backendPath == "" { // With another program, this could change something that somebody needs.
		t.Run("writes of the example", func(t *testing.T) {
			const snapshot = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
			publish := func(handle, tip, more string) string {
				return fmt.Sprintf(`{"handle":%q,"base":"76543210fedcba9876543210fedcba9876543210","expected_tip":%q,"snapshot":%q,"paths":[%s}`, handle, tip, snapshot, more)
			}
			const all = `"main.go","docs/new.md","docs/old.md"]`
			const target = `{"handle":"sample-1","head":"89abcdef0123456789abcdef0123456789abcdef"`
			for _, tc := range []struct{ op, args, want string }{
				{"hold", target + "}", "ok  "},
				{"hold", target + `,"reason":"Wait for the release."}`, "ok  "},
				{"release_hold", target + `,"hold":5}`, "ok  "},
				{"release_hold", target + `,"hold":6}`, "refused not_found hold"},
				{"publish", publish("sample-2", "absent", all+`,"title":"Example","inputs":{"risk":"None.","areas":["docs"]}`), "ok  "},
				{"publish", publish("sample-2", "absent", all+`,"title":"Example"`), "refused requirements_not_met "},
				{"publish", publish("sample-2", "absent", all+`,"inputs":{"other":"x"}`), "invalid_request invalid_value inputs"},
				{"publish", publish("sample-2", "absent", "]"), "refused requirements_not_met "},
				{"publish", publish("sample-1", "89abcdef0123456789abcdef0123456789abcdef", "]"), "ok  "},
				{"publish", publish("sample-1", "absent", "]"), "refused stale_revision expected_tip"},
				{"refresh", `{"handle":"sample-1"}`, "ok  "},
				{"retire", `{"handle":"sample-1"}`, "refused pull_request_open "},
				{"retire", `{"handle":"sample-2"}`, "refused local_changes "},
				{"retire", `{"handle":"sample-2","discard":"` + snapshot + `"}`, "ok  "},
				// Only claim, refresh and resolve are possible during a merge.
				{"claim", `{"handle":"sample-3"}`, "ok  "},
				{"refresh", `{"handle":"sample-3"}`, "ok  "},
				{"resolve", `{"handle":"sample-3","step":"complete","keep":["logo.png"]}`, "ok  "},
				{"resolve", `{"handle":"sample-3","step":"complete"}`, "refused requirements_not_met "},
				{"resolve", `{"handle":"sample-3","step":"complete","keep":["main.go","logo.png"]}`, "refused requirements_not_met "},
				{"resolve", `{"handle":"sample-3","step":"abort"}`, "ok  "},
				{"hold", strings.Replace(target, "sample-1", "sample-3", 1) + "}", "refused unresolved "},
				{"retire", `{"handle":"sample-3","discard":"` + snapshot + `"}`, "refused unresolved "},
				{"publish", publish("sample-3", "absent", "]"), "refused unresolved "},
			} {
				res := askSession(t, path, testSession, tc.op, tc.args)
				if got := fmt.Sprintf("%s %s %s", res.Outcome, res.Reason, res.Field); got != tc.want {
					t.Errorf("%s %s: got %q, want %q", tc.op, tc.args, got, tc.want)
				}
			}
		})
	}
	t.Run("workspace", func(t *testing.T) {
		if base == "" {
			t.Skip("creates a workspace, so it needs -base")
		}
		checkWorkspace(t, path, repo, base, supported)
	})
	// Last, because it ends the lease of the new workspace.
	t.Run("release", func(t *testing.T) {
		res := askSession(t, path, testSession, "release", "{}")
		if res.Reason == contract.BackendUnavailable {
			t.Skip("the program does not support release")
		}
		if res.Outcome != contract.OK {
			t.Errorf("got %+v, want ok", res)
		}
	})
}

const testSession = "0000000000000000000000000000000000000000000000000000000000000001"

// checkWorkspace creates one workspace, but only after the program has refused
// the requests that must not create one.
func checkWorkspace(t *testing.T, path, repo, base string, supported map[string]bool) {
	prepare := func(session, repo, base string) contract.Response {
		return askSession(t, path, session, "prepare", fmt.Sprintf(`{"repository":%q,"base":%q}`, repo, base))
	}
	listed := false // The program supports lanes. An empty list does not show this.
	lanes := func() []contract.Lane {
		res := askRead(t, path, "lanes", "{}")
		list, ok := res.Data.(contract.LaneList)
		if !ok && (listed || res.Reason != contract.BackendUnavailable) {
			t.Fatalf("lanes: got %+v, want ok", res)
		}
		listed = ok
		return list.Lanes
	}
	before := lanes()
	unchanged := func() {
		if !listed {
			t.Log("not checked, because the program does not support lanes: refused requests create nothing")
			return
		}
		var added []string
		for _, l := range lanes() {
			if !slices.ContainsFunc(before, func(old contract.Lane) bool { return old.Handle == l.Handle }) {
				added = append(added, l.Handle)
			}
		}
		if added != nil {
			t.Fatalf("after refused requests, lanes shows new workspaces: %q. Another session could also have created them", added)
		}
	}
	res := prepare(testSession, repo, strings.Repeat("0", len(base)))
	if res.Reason == contract.BackendUnavailable {
		unchanged()
		t.Skip("the program does not support prepare")
	}
	if res.Reason != contract.StaleRevision || res.Field != "base" {
		t.Fatalf("with a base that is not the tip: got %+v, want refused with stale_revision for base", res)
	}
	if res := prepare(testSession, "pr-guard-does-not-exist", base); res.Reason != contract.NotFound || res.Field != "repository" {
		t.Fatalf("in an unknown repository: got %+v, want refused with not_found for repository", res)
	}
	if res := prepare("", repo, base); res.Outcome != contract.Refused {
		t.Fatalf("without a session: got %+v, want refused", res)
	}
	unchanged()

	res = askSession(t, path, testSession, "prepare", fmt.Sprintf(`{"repository":%q}`, repo))
	if res.Outcome != contract.OK || res.Data.(contract.Prepared).Base != base {
		t.Fatalf("without a base: got %+v, want ok with the tip", res)
	}
	other := res.Data.(contract.Prepared)
	t.Logf("created the workspace %s", other.Handle)
	res = prepare(testSession, repo, base)
	if res.Outcome != contract.OK {
		t.Fatalf("got %+v, want ok", res)
	}
	created := res.Data.(contract.Prepared)
	t.Logf("created the workspace %s", created.Handle)
	isOld := func(l contract.Lane) bool { return l.Handle == created.Handle || l.Handle == other.Handle }
	// The files can be somebody's work. Only the example can return a workspace again,
	// because it has just one and does not say where its files are.
	if (created.Path != "" || *backendPath != "") && (created.Handle == other.Handle || slices.ContainsFunc(before, isOld)) {
		t.Fatalf("prepare returned %s, then %s: want two new workspaces", other.Handle, created.Handle)
	}
	preview := func() contract.Report {
		res := askSession(t, path, testSession, "preview", fmt.Sprintf(`{"handle":%q}`, created.Handle))
		report, _ := res.Data.(contract.Report)
		if (supported["preview"] || res.Reason != contract.BackendUnavailable) && report.Workspace != created.Workspace {
			t.Errorf("preview: got %+v, want a report for %+v", res, created)
		}
		return report
	}
	if !listed { // Nothing shows that the workspaces are new.
		preview()
		t.Log("not checked, because this needs lanes: other operations on the new workspaces")
		return
	}
	after := lanes()
	if noSess := askSession(t, path, "", "lanes", "{}"); noSess.Outcome != contract.OK {
		t.Errorf("lanes without a session: got %+v, want ok", noSess)
	} else if list, ok := noSess.Data.(contract.LaneList); !ok {
		t.Errorf("lanes without a session: got %+v, want LaneList", noSess)
	} else {
		for _, l := range list.Lanes {
			if l.Holder == contract.HolderSelf {
				t.Errorf("lanes without a session reports %s with holder self", l.Handle)
			}
		}
	}
	for _, w := range []contract.Prepared{created, other} {
		if !slices.ContainsFunc(after, func(l contract.Lane) bool {
			return l.Handle == w.Handle && l.Repository == repo && l.Base == base && l.Path == w.Path && l.Holder == contract.HolderSelf
		}) {
			t.Fatalf("lanes does not show the workspace %+v with the holder self: %+v", w, after)
		}
		for _, l := range slices.Concat(before, after) {
			if l.Handle != w.Handle && samePath(l.Path, w.Path) {
				t.Fatalf("the workspaces %s and %s have the same path %s", l.Handle, w.Handle, w.Path)
			}
		}
	}
	if supported["claim"] {
		checkClaim(t, path, created.Workspace)
	}
	noDiscard := false // A program can refuse discard until it supports it.
	for _, tc := range []struct {
		op, args string
		want     []string
	}{
		{"hold", fmt.Sprintf(`{"handle":%q,"head":%q}`, created.Handle, base), unpublished},
		{"hold", fmt.Sprintf(`{"handle":%q,"head":%q,"reason":"Wait for the release."}`, created.Handle, base), unpublished},
		{"release_hold", fmt.Sprintf(`{"handle":%q,"head":%q,"hold":1}`, created.Handle, base), unpublished},
		// The path does not exist either, so there is nothing that a faulty program could publish.
		{"publish", fmt.Sprintf(`{"handle":%q,"base":%q,"expected_tip":"absent","snapshot":%q,"paths":["pr-guard-does-not-exist"]}`,
			created.Handle, base, strings.Repeat("0", 64)), []string{"stale_revision snapshot", "stale_revision expected_tip"}},
		{"resolve", fmt.Sprintf(`{"handle":%q,"step":"abort"}`, created.Handle), []string{"requirements_not_met "}},
		{"resolve", fmt.Sprintf(`{"handle":%q,"step":"complete","keep":["pr-guard-does-not-exist"]}`, created.Handle), []string{"requirements_not_met "}},
		{"retire", fmt.Sprintf(`{"handle":%q,"discard":%q}`, created.Handle, strings.Repeat("0", 64)), []string{"stale_revision discard", cannotDiscard}},
	} {
		if supported[tc.op] {
			res := checkRefused(t, path, tc.op, tc.args, tc.want)
			noDiscard = noDiscard || res.Field == "discard" && res.Reason == contract.InvalidValue
		}
	}
	if supported["refresh"] {
		args := fmt.Sprintf(`{"handle":%q}`, created.Handle)
		checkNotHolder(t, path, "refresh", args)
		res := askSession(t, path, testSession, "refresh", args)
		if r, _ := res.Data.(contract.Refreshed); r.State == contract.RefreshCurrent || r.State == contract.RefreshUpdated {
			created.Base = r.Base // The tip can have moved.
		} else {
			t.Errorf("refresh of a new workspace: got %+v, want the state current or updated", res)
		}
	}
	first := preview()
	if supported["preview"] && first.Handle != "" {
		res := askSession(t, path, "", "preview", fmt.Sprintf(`{"handle":%q}`, created.Handle))
		if report, ok := res.Data.(contract.Report); res.Outcome != contract.OK || !ok || report.Workspace != created.Workspace {
			t.Errorf("preview without a session: got %+v, want ok for %+v", res, created.Workspace)
		}
	}
	if supported["publish"] && first.Handle != "" {
		checkRefused(t, path, "publish", fmt.Sprintf(`{"handle":%q,"base":%q,"expected_tip":"absent","snapshot":%q,"paths":[]}`,
			created.Handle, created.Base, first.Snapshot), []string{"requirements_not_met ", "stale_revision expected_tip"})
	}
	retire := supported["retire"] && *backendPath != ""
	if retire {
		checkRetire(t, path, other.Handle, "")
	}
	if first.Handle == "" || created.Path == "" {
		t.Log("not checked, because this needs a path: the preview of a changed workspace")
		if retire && !t.Failed() {
			checkRetire(t, path, created.Handle, "")
		}
		return
	}
	const name = "pr-guard-conformance"
	f, err := os.OpenFile(filepath.Join(created.Path, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("a new file in the workspace: %v", err)
	}
	defer f.Close()
	last := first.Snapshot
	for _, content := range []string{"", "changed"} {
		if _, err := f.WriteString(content); err != nil {
			t.Fatal(err)
		}
		next := preview()
		if next.Snapshot == last || !slices.Contains(next.Changes, contract.Change{Status: "??", Path: name}) {
			t.Errorf("preview after writing %q to %s: got %+v, want this change and another snapshot", content, name, next)
		}
		last = next.Snapshot
	}
	f.Close() // An open file can prevent the removal.
	if retire && !t.Failed() && noDiscard {
		// The current snapshot must give the same answer. Then only the file of
		// this test is in the way.
		args := fmt.Sprintf(`{"handle":%q}`, created.Handle)
		checkRefused(t, path, "retire", args, []string{"local_changes "})
		checkRefused(t, path, "retire", fmt.Sprintf(`{"handle":%q,"discard":%q}`, created.Handle, last), []string{cannotDiscard})
		if t.Failed() {
			return
		}
		t.Log("not checked, because the program cannot discard: retire with discard")
		if err := os.Remove(f.Name()); err != nil {
			t.Fatal(err)
		}
		checkRetire(t, path, created.Handle, "")
	} else if retire && !t.Failed() {
		checkRefused(t, path, "retire", fmt.Sprintf(`{"handle":%q,"discard":%q}`, created.Handle, first.Snapshot), []string{"stale_revision discard"})
		checkRetire(t, path, created.Handle, last)
	}
}

// checkRetire removes a workspace that the test has created. With discard, it has
// local changes.
func checkRetire(t *testing.T, path, handle, discard string) {
	args := fmt.Sprintf(`{"handle":%q}`, handle)
	if discard != "" {
		checkRefused(t, path, "retire", args, []string{"local_changes "})
		args = fmt.Sprintf(`{"handle":%q,"discard":%q}`, handle, discard)
	}
	res := askSession(t, path, testSession, "retire", args)
	if retired, _ := res.Data.(contract.Retired); res.Outcome != contract.OK || discard == "" && len(retired.Kept) > 0 {
		t.Errorf("retire: got %+v, want ok, and nothing kept without changes", res)
		return
	}
	t.Logf("retired the workspace %s", handle)
	if res := askSession(t, path, testSession, "retire", args); res.Reason != contract.UnknownWorkspace {
		t.Errorf("a repeated retire: got %+v, want refused with unknown_workspace", res)
	}
	list, _ := askRead(t, path, "lanes", "{}").Data.(contract.LaneList)
	if slices.ContainsFunc(list.Lanes, func(l contract.Lane) bool { return l.Handle == handle }) {
		t.Errorf("lanes still shows the retired workspace %s", handle)
	}
}

const otherSession = "0000000000000000000000000000000000000000000000000000000000000002"

// unpublished has the refusals of a request that needs a published commit.
var unpublished = []string{"stale_revision head", "not_found handle"}

// cannotDiscard is the answer to retire with any discard of a program that does
// not support it.
const cannotDiscard = "invalid_value discard"

// checkRefused makes a request that no program can accept for a new workspace of
// testSession, so it changes nothing. want has a reason and a field each.
func checkRefused(t *testing.T, path, op, args string, want []string) contract.Response {
	res := askSession(t, path, testSession, op, args)
	// A reason fits only one outcome, and the adapter drops any other.
	if !slices.Contains(want, string(res.Reason)+" "+res.Field) {
		t.Errorf("%s %s: got %+v, want a refusal with one of %q", op, args, res, want)
	}
	checkNotHolder(t, path, op, args)
	return res
}

// checkNotHolder makes a request for a workspace of testSession in another one.
func checkNotHolder(t *testing.T, path, op, args string) {
	if *backendPath == "" {
		return // The example has no records of its holders.
	}
	if res := askSession(t, path, otherSession, op, args); res.Outcome != contract.Refused || res.Reason != contract.NotHolder {
		t.Errorf("%s by another session: got %+v, want refused with not_holder", op, res)
	}
}

// checkClaim claims a workspace that testSession holds.
func checkClaim(t *testing.T, path string, w contract.Workspace) {
	args := fmt.Sprintf(`{"handle":%q}`, w.Handle)
	if *backendPath != "" { // The example has no records of its holders.
		if res := askSession(t, path, otherSession, "claim", args); res.Outcome != contract.Refused || res.Reason != contract.Held {
			t.Errorf("claim by another session: got %+v, want refused with held", res)
		}
	}
	res := askSession(t, path, testSession, "claim", args)
	if claimed, _ := res.Data.(contract.Claimed); claimed.Workspace != w || claimed.TakenOver || claimed.Unresolved {
		t.Errorf("claim by the holder: got %+v, want ok for %+v, not taken over or unresolved", res, w)
	}
}

// samePath also recognizes one directory under two names.
func samePath(a, b string) bool {
	x, errX := os.Stat(a)
	y, errY := os.Stat(b)
	return a != "" && a == b || errX == nil && errY == nil && os.SameFile(x, y)
}

// Only a workspace that is surely new gets a file. The program has the lane mine
// and creates two others, in the directories first and new.
func TestConformanceWritesOnlyToNewWorkspace(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const tip = "76543210fedcba9876543210fedcba9876543210" // Also the base of the example.
	for name, tc := range map[string]struct{ fault, says, file string }{
		"correct":               {"", "created the workspace w2", "changed"},
		"no lanes":              {"lanes=no", "not checked, because this needs lanes", ""},
		"lane of another base":  {"base=2222222222222222222222222222222222222222", "lanes does not show", ""},
		"lane of another path":  {`shown="$d/first"`, "lanes does not show", ""},
		"lane of somebody else": {"holder=other", "lanes does not show", ""},
		"path of an old lane":   {`new="$d/mine"`, "the workspaces mine and w2 have the same path", ""},
		"link to an old lane":   {`new="$d/link"`, "the workspaces mine and w2 have the same path", ""},
		"path used twice":       {`new="$d/first"`, "the workspaces w1 and w2 have the same path", ""},
		"old handle":            {`handle=mine new="$d/mine"`, "prepare returned w1, then mine", ""},
		"old handle, no flags":  {`handle=mine new="$d/mine"`, "prepare returned w1, then mine", ""},
		"repeated handle":       {`handle=w1 new="$d/first"`, "prepare returned w1, then w1", ""},
		"existing file":         {`f="$d/new/pr-guard-conformance"; [ -e "$f" ] || echo theirs >"$f"`, "file exists", "theirs\n"},
	} {
		t.Run(name, func(t *testing.T) {
			p, dir := testProgram(t, `tip=`+tip+`
mkdir -p "$d/mine" "$d/first" "$d/new" && ln -sfn "$d/mine" "$d/link"
base=$tip holder=self new="$d/new" shown= lanes=yes handle=w2 n=$(cat "$d/n" 2>/dev/null)
`+tc.fault+`
lane() { echo '{"handle":"'$1'","repository":"sample","base":"'$base'","created_at":"2026-01-01T00:00:00Z","holder":"'$holder'","unresolved":false,"path":"'$2'"}'; }
reply() { echo '{"version":1,"outcome":"'$1'",'$2'}'; exit; }
request=$(cat)
case $request in
*'"retire"'*does-not-exist*) reply refused '"reason":"unknown_workspace"' ;;
*'"retire"'*) echo "$request" >>"$d/retire" ;;
*'"base":"0000'*) reply refused '"reason":"stale_revision","field":"base"' ;;
*does-not-exist*) reply refused '"reason":"not_found","field":"repository"' ;;
*'"session"'*'"prepare"'*)
	n=$((n + 1)) && echo $n >"$d/n" && [ $n = 1 ] && new=$d/first handle=w1
	reply ok '"data":{"repository":"sample","base":"'$tip'","handle":"'$handle'","path":"'$new'"}' ;;
*'"preview"'*) reply ok '"data":{"repository":"sample","base":"'$tip'","handle":"'$handle'","snapshot":"`+strings.Repeat("0", 64)+`","changes":[],"requirements":[]}' ;;
*'"lanes"'*)
	case $request in *'"session"'*) ;; *) holder=none ;; esac
	list=$(lane mine "$d/mine")
	[ -z "$n" ] || list=$list,$(lane w1 "$d/first")
	[ "$n$handle" != 2w2 ] || list=$list,$(lane w2 "${shown:-$new}")
	[ $lanes = no ] || reply ok '"data":{"synthetic":false,"repositories":["sample"],"lanes":['"$list"']}' ;;
esac
reply refused '"reason":"backend_unavailable"'`)
			flags := []string{"-backend=" + p.path, "-repository=sample", "-pull-request=7", "-base=" + tip}
			if name == "old handle, no flags" {
				// Without flags, the test builds the example. This go command gives it the program instead.
				if err := os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\ncp '"+p.path+"' \"$3\"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
				flags = nil
			}
			out, _ := exec.Command(exe, append([]string{"-test.run=^TestConformance$/^(workspace|retire_with_an_unknown_handle)$", "-test.v"}, flags...)...).CombinedOutput()
			if !strings.Contains(string(out), tc.says) {
				t.Errorf("want %q in the output:\n%s", tc.says, out)
			}
			var got string
			for _, workspace := range []string{"mine", "first", "new"} {
				content, _ := os.ReadFile(filepath.Join(dir, workspace, "pr-guard-conformance"))
				got += string(content)
				if tc.file == "" && exists(filepath.Join(dir, workspace, "pr-guard-conformance")) {
					t.Errorf("the test wrote to %s", workspace)
				}
			}
			if got != tc.file {
				t.Errorf("got file content %q, want %q", got, tc.file)
			}
			if asked := exists(filepath.Join(dir, "retire")); asked != (tc.file != "") {
				t.Errorf("asked to retire a workspace: %t, but only new workspaces can be removed", asked)
			}
		})
	}
}

// A program that cannot discard yet passes, but only if it says so for every
// snapshot.
func TestConformanceWithoutDiscard(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const tip = "76543210fedcba9876543210fedcba9876543210"
	for name, tc := range map[string]struct {
		current, says string // current answers retire with the current snapshot.
		passes        bool
	}{
		"every snapshot":      {`reply invalid_request '"reason":"invalid_value","field":"discard"'`, "the program cannot discard", true},
		"only a stale one":    {`reply refused '"reason":"local_changes"'`, "want a refusal with one of", false},
		"stale_revision, too": {`reply refused '"reason":"stale_revision","field":"discard"'`, "want a refusal with one of", false},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := testProgram(t, `tip=`+tip+`
reply() { echo '{"version":1,"outcome":"'$1'",'$2'}'; exit; }
request=$(cat)
handle=${request#*'"handle":"'} handle=${handle%%'"'*}
f="$d/$handle/pr-guard-conformance"
size=0; [ ! -e "$f" ] || size=$(($(wc -c <"$f") + 1))
snapshot=1$(printf %063d $size) # Never 64 zeros, which stand for a stale one.
lane() { [ -e "$d/$1/gone" ] || [ ! -d "$d/$1" ] || echo '{"handle":"'$1'","repository":"sample","base":"'$tip'","created_at":"2026-01-01T00:00:00Z","holder":"'${holder:-self}'","unresolved":false,"path":"'$d/$1'"},'; }
case $request in
*'"retire"'*does-not-exist*)
	case $request in *'"session"'*) reply refused '"reason":"unknown_workspace"' ;; esac
	reply refused '"reason":"backend_unavailable"' ;;
*'"preview"'*pr-guard-does-not-exist*) reply refused '"reason":"unknown_workspace"' ;;
*'"base":"0000'*) reply refused '"reason":"stale_revision","field":"base"' ;;
*'"repository":"pr-guard-does-not-exist"'*) reply refused '"reason":"not_found","field":"repository"' ;;
*'"session"'*'"prepare"'*)
	handle=w1; [ ! -d "$d/w1" ] || handle=w2
	mkdir "$d/$handle"
	reply ok '"data":{"repository":"sample","base":"'$tip'","handle":"'$handle'","path":"'$d/$handle'"}' ;;
*'"lanes"'*)
	case $request in *'"session"'*) holder=self ;; *) holder=none ;; esac
	list=$(lane w1)$(lane w2)
	reply ok '"data":{"synthetic":false,"repositories":["sample"],"lanes":['"${list%,}"']}' ;;
*'"preview"'*)
	changes=; [ $size = 0 ] || changes='{"status":"??","path":"pr-guard-conformance"}'
	reply ok '"data":{"repository":"sample","base":"'$tip'","handle":"'$handle'","snapshot":"'$snapshot'","changes":['"$changes"'],"requirements":[]}' ;;
*'"retire"'*)
	[ ! -e "$d/$handle/gone" ] || reply refused '"reason":"unknown_workspace"'
	case $request in
	*`+otherSession+`*) reply refused '"reason":"not_holder"' ;;
	*'"discard":"'$snapshot'"'*) [ $size = 0 ] || `+tc.current+` ;;
	esac
	case $request in *'"discard"'*) reply invalid_request '"reason":"invalid_value","field":"discard"' ;; esac
	[ $size = 0 ] || reply refused '"reason":"local_changes"'
	: >"$d/$handle/gone"
	reply ok '"data":{"repository":"sample","handle":"'$handle'","kept":[]}' ;;
esac
reply refused '"reason":"backend_unavailable"'`)
			out, err := exec.Command(exe, "-test.run=^TestConformance$/^(lanes|unknown_handle|retire_with_an_unknown_handle|workspace)$",
				"-test.v", "-backend="+p.path, "-repository=sample", "-pull-request=7", "-base="+tip).CombinedOutput()
			if (err == nil) != tc.passes || !strings.Contains(string(out), tc.says) {
				t.Errorf("got %v, want passes=%t and %q in the output:\n%s", err, tc.passes, tc.says, out)
			}
		})
	}
}

func askRead(t *testing.T, path, op, args string) contract.Response {
	t.Helper()
	return askSession(t, path, testSession, op, args)
}

// askSession checks the reply to one valid request with the rules of the
// adapter. It also rejects fields that the contract does not define, because the
// adapter drops them silently.
func askSession(t *testing.T, path, session, op, args string) (res contract.Response) {
	t.Helper()
	ctx, version, raw := t.Context(), contract.Version, ask(t, path, contract.Version, session, op, args)
	reply := decodeReply(programRequest{Version: version, Operation: contract.Operation(op)}, raw, func(string) {})
	switch contract.Operation(op) {
	case contract.OpPrepare:
		res = contract.Prepare(ctx, func(context.Context, contract.PrepareRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpClaim:
		res = contract.Claim(ctx, func(context.Context, contract.ClaimRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpPublish:
		res = contract.Publish(ctx, func(context.Context, contract.PublishRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpHold:
		res = contract.Hold(ctx, func(context.Context, contract.HoldRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpReleaseHold:
		res = contract.ReleaseHold(ctx, func(context.Context, contract.ReleaseRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpRefresh:
		res = contract.Refresh(ctx, func(context.Context, contract.RefreshRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpResolve:
		res = contract.Resolve(ctx, func(context.Context, contract.ResolveRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpRetire:
		res = contract.Retire(ctx, func(context.Context, contract.RetireRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpPreview:
		res = contract.Preview(ctx, func(context.Context, contract.PreviewRequest) contract.Response { return reply }, version, []byte(args))
	case contract.OpRelease:
		res = contract.ReleaseLeases(ctx, func(context.Context, contract.ReleaseLeasesRequest) contract.Response { return reply }, version)
	default:
		res = contract.Read(ctx, func(context.Context, contract.Request) contract.Response { return reply }, version, contract.Operation(op), []byte(args))
	}
	if res.Outcome == contract.Uncertain {
		t.Fatalf("the adapter does not accept this reply to %s %s: %s\n%s", op, args, whyRejected(contract.Operation(op), raw), raw)
	}
	known, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(jsonValue(t, raw), jsonValue(t, known)) {
		t.Errorf("the reply to %s %s has unknown or empty fields: got %s, the adapter uses %s", op, args, raw, known)
	}
	return res
}

// formats has the values that the adapter accepts in a field of any result.
var formats = map[string]string{
	"outcome":    `^(ok|refused|invalid_request)$`,
	"state":      `^(open|closed|merged|current|updated|conflicted|resolving|aborted)$`,
	"next_step":  `^(refresh|fix_checks|address_review|release_hold|wait|ask_maintainer)$`,
	"text":       `^[^\x00-\x08\x0b-\x1f\x7f-\x9f]+$`,
	"excerpt":    `^[^\x00-\x08\x0b-\x1f\x7f-\x9f]+$`,
	"conclusion": `^(pending|success|failure|canceled|skipped)$`,
	"event":      `^(ci_completed|settled|timeout)$`,
	"holder":     `^(self|other|none)$`,
	"remaining":  `^(none|self|other)$`,
	"head":       `^([0-9a-f]{40}|[0-9a-f]{64})$`,
	"base":       `^([0-9a-f]{40}|[0-9a-f]{64})$`,
	"repository": `^[a-z0-9][a-z0-9_-]{0,63}$`,
	"handle":     `^[a-z0-9][a-z0-9_-]{0,63}$`,
	"commit":     `^([0-9a-f]{40}|[0-9a-f]{64})$`,
	"remote_tip": `^([0-9a-f]{40}|[0-9a-f]{64})$`,
	"snapshot":   `^[0-9a-f]{64}$`,
	"evidence":   `^(missing|passed|failed)$`,
	"status":     `^( [MTADRC]|[MTARC][ MTD]|D |DD|AU|UD|UA|DU|AA|UU|\?\?)$`,
	"created_at": `^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`,
}

// whyRejected names the first failed check, for the author of the program only.
func whyRejected(op contract.Operation, raw []byte) string {
	if _, err := parseReply(op, raw); err != nil {
		return err.Error()
	}
	var reply any
	json.Unmarshal(raw, &reply)
	if why := wrongValue("", reply); why != "" {
		return why
	}
	return "the values do not fit the request or each other, see docs/contract.md"
}

func wrongValue(path string, value any) string {
	switch v := value.(type) {
	case map[string]any:
		for _, name := range slices.Sorted(maps.Keys(v)) {
			s, ok := v[name].(string)
			if format := formats[name]; ok && format != "" && !regexp.MustCompile(format).MatchString(s) {
				return fmt.Sprintf("%s/%s: %q does not match %s", path, name, s, format)
			}
			if why := wrongValue(path+"/"+name, v[name]); why != "" {
				return why
			}
		}
	case []any:
		for i, item := range v {
			if why := wrongValue(fmt.Sprintf("%s/%d", path, i), item); why != "" {
				return why
			}
		}
	}
	return ""
}

// ask runs the program like the adapter, but shows what went wrong.
func ask(t *testing.T, path string, version int, session, op, args string) []byte {
	t.Helper()
	var wait waitInput // Other operations have no timeout.
	if err := json.Unmarshal([]byte(args), &wait); err != nil {
		t.Fatal(err)
	}
	limit := timeLimit(contract.Operation(op), time.Duration(wait.TimeoutMS)*time.Millisecond)
	if session != "" {
		session = fmt.Sprintf(`"session":%q,`, session)
	}
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
	cmd.Env, cmd.Dir, cmd.WaitDelay = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}, "/", stopGrace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	// A later version of the adapter can add a field.
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"version":%d,%s"operation":%q,"arguments":%s,"added_later":{}}`, version, session, op, args))
	stdout, err := newStream(maxMessage)
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := newStream(maxStderr)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = stdout.w, stderr.w
	start := time.Now()
	if err = cmd.Start(); err == nil {
		err = cmd.Wait()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // A child of the program can still run.
	}
	took := time.Since(start)
	reply, whole := stdout.finish()
	text, _ := stderr.finish()
	if err != nil || !whole {
		t.Fatalf("%s %s: %v after %v, whole reply: %t\nstdout: %s\nstderr: %s", op, args, err, took, whole, reply, text)
	}
	return reply
}

func jsonValue(t *testing.T, raw []byte) (v any) {
	t.Helper()
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("not one JSON value: %v: %s", err, raw)
	}
	return v
}
