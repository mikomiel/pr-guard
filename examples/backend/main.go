// Command backend is an example of a backend program for pr-guard. It answers
// from fixed data and changes nothing. A real program asks a forge, takes its
// principal and credentials from its own configuration and keeps records of its
// workspaces. See docs/contract.md for the rules.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"
)

const (
	repository  = "sample"
	pullRequest = 7
	head        = "89abcdef0123456789abcdef0123456789abcdef"
	base        = "76543210fedcba9876543210fedcba9876543210" // The current tip.
	reviewed    = "sample-1"                                 // Its pull request has all changes.
	workspace   = "sample-2"
	merging     = "sample-3"                                 // A refresh has left a merge with a conflict.
	logo        = "logo.png"                                 // In conflict there: one side has deleted it.
	oldBase     = "00000000fedcba9876543210fedcba9876543210" // Where merging started.
	mergeCommit = "11111111fedcba9876543210fedcba9876543210"
	newCommit   = "22222222fedcba9876543210fedcba9876543210"
	snapshot    = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	lastCursor  = 3
	holdID      = 5
)

type request struct {
	Version   int             `json:"version"`
	Session   string          `json:"session"`
	Operation string          `json:"operation"`
	Arguments json.RawMessage `json:"arguments"` // Another version can have other types.
}

type arguments struct {
	Repository  string `json:"repository"`
	PullRequest int64  `json:"pull_request"`
	After       int64  `json:"after"`
	TimeoutMS   int64  `json:"timeout_ms"`
	Until       string `json:"until"`
	Base        string `json:"base"`
	Handle      string `json:"handle"`
	Head        string `json:"head"`
	Hold        int64  `json:"hold"`
	Step        string `json:"step"`
	Discard     string `json:"discard"`

	Keep        []string       `json:"keep"`
	ExpectedTip string         `json:"expected_tip"`
	Snapshot    string         `json:"snapshot"`
	Paths       []string       `json:"paths"`
	Title       string         `json:"title"`
	Inputs      map[string]any `json:"inputs"`
}

type reply struct {
	Version  int      `json:"version"`
	Outcome  string   `json:"outcome"`
	Reason   string   `json:"reason,omitempty"`
	Field    string   `json:"field,omitempty"`
	Problems []object `json:"problems,omitempty"`
	Data     object   `json:"data,omitempty"`
}

type object map[string]any

func main() {
	var r request
	err := json.NewDecoder(os.Stdin).Decode(&r)
	if err == nil {
		res := answer(r)
		res.Version = r.Version
		err = json.NewEncoder(os.Stdout).Encode(res)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func answer(r request) reply {
	unavailable := reply{Outcome: "refused", Reason: "backend_unavailable"}
	if r.Version != 1 {
		return unavailable
	}
	var args arguments
	if json.Unmarshal(r.Arguments, &args) != nil {
		return reply{Outcome: "invalid_request", Reason: "malformed_arguments"}
	}
	switch r.Operation {
	case "prepare":
		return prepare(r.Session, args)
	case "claim":
		return claim(r, args)
	case "publish":
		return publish(r, args)
	case "hold", "release_hold":
		return hold(r, args)
	case "refresh", "resolve":
		return refresh(r, args)
	case "retire":
		return retire(r, args)
	case "preview":
		return preview(args)
	case "release":
		return reply{Outcome: "ok"} // There are no leases to end.
	}
	data := object{"synthetic": true, "repository": repository, "pull_request": pullRequest, "head": head}
	switch r.Operation {
	case "lanes":
		holder := "none"
		if r.Session != "" {
			holder = "self" // See prepare.
		}
		data = object{"synthetic": true, "repositories": []string{repository}, "lanes": []object{
			{"handle": reviewed, "repository": repository, "base": base, "created_at": "2026-01-01T00:00:00Z",
				"holder": holder, "unresolved": false, "pull_request": pullRequest, "head": head},
			{"handle": workspace, "repository": repository, "base": base, "created_at": "2026-01-02T00:00:00Z",
				"holder": holder, "unresolved": false},
			{"handle": merging, "repository": repository, "base": oldBase, "created_at": "2026-01-03T00:00:00Z",
				"holder": holder, "unresolved": true},
		}}
	case "status":
		data["conclusion"] = "failure"
	case "publish_requirements":
		data["required_checks"] = []object{{"name": "test"}, {"name": "lint"}}
	case "workflow_status":
		data["state"], data["draft"], data["next_step"] = "open", true, "fix_checks"
		data["findings"] = []object{{"blocking": true, "text": "main.go: the error is ignored."}, {"blocking": false, "text": "A shorter name would do."}}
	case "ci_status":
		data["checks"] = []object{
			{"name": "test", "run": 1, "attempt": 2, "conclusion": "failure", "excerpt": "--- FAIL: TestSample\n    got 1, want 2"},
			{"name": "lint", "conclusion": "success"},
		}
	case "wait_event":
	default:
		return unavailable
	}
	if args.Repository != "" && args.Repository != repository {
		return reply{Outcome: "refused", Reason: "not_found", Field: "repository"}
	}
	if r.Operation != "lanes" && args.PullRequest != pullRequest {
		return reply{Outcome: "refused", Reason: "not_found", Field: "pull_request"}
	}
	if r.Operation == "wait_event" {
		switch {
		case args.After > lastCursor:
			return reply{Outcome: "refused", Reason: "unknown_cursor", Field: "after", Problems: []object{
				{"field": "after", "message": "This cursor is not from the current head. Start again with 0."},
			}}
		case args.Until == "settled": // The next step is known and is not wait.
			data["event"], data["cursor"] = "settled", args.After
		case args.Until != "":
			return reply{Outcome: "invalid_request", Reason: "invalid_value", Field: "until"}
		case args.After < lastCursor:
			data["event"], data["cursor"], data["run"], data["attempt"] = "ci_completed", lastCursor, 1, 2
		default:
			time.Sleep(time.Duration(args.TimeoutMS) * time.Millisecond)
			data["event"], data["cursor"] = "timeout", args.After
		}
	}
	return reply{Outcome: "ok", Data: data}
}

// prepare always answers with the same workspace. A real program creates a new
// one, makes the session its holder and records both. It can add the path. This
// one has no records, so it treats every session as the holder of every workspace.
func prepare(session string, args arguments) reply {
	switch {
	case session == "":
		return reply{Outcome: "refused", Reason: "backend_unavailable"}
	case args.Repository != repository:
		return reply{Outcome: "refused", Reason: "not_found", Field: "repository"}
	case args.Base != "" && args.Base != base:
		return reply{Outcome: "refused", Reason: "stale_revision", Field: "base", Problems: []object{
			{"field": "base", "message": "A workspace can start only from the current tip. Without base, it does."},
		}}
	}
	return reply{Outcome: "ok", Data: object{"repository": repository, "base": base, "handle": workspace}}
}

// checkHolder has the conditions that come first for claim and for every write.
// A real program also refuses if another session holds the workspace or a write
// to it is running.
func checkHolder(r request, handle string) (refusal reply, ok bool) {
	switch {
	case r.Session == "":
		return reply{Outcome: "refused", Reason: "backend_unavailable"}, false
	case handle != reviewed && handle != workspace && handle != merging:
		return reply{Outcome: "refused", Reason: "unknown_workspace"}, false
	case handle == merging && r.Operation != "claim" && r.Operation != "refresh" && r.Operation != "resolve":
		return reply{Outcome: "refused", Reason: "unresolved", Problems: []object{
			{"message": "A merge is not finished. Call refresh, then resolve."},
		}}, false
	}
	return reply{}, true
}

func claim(r request, args arguments) reply {
	if refusal, ok := checkHolder(r, args.Handle); !ok {
		return refusal
	}
	data := object{"repository": repository, "base": base, "handle": args.Handle,
		"lease_seconds": 1800, "unresolved": false, "taken_over": false}
	if args.Handle == merging {
		data["base"], data["unresolved"] = oldBase, true
	}
	return reply{Outcome: "ok", Data: data}
}

// publish has no records and does not use the body. A real program records the
// request before it commits, so that a repeat finishes the first publication. It
// also records the commit before the push, or proves it afterwards from the
// record, including the content.
func publish(r request, args arguments) reply {
	if refusal, ok := checkHolder(r, args.Handle); !ok {
		return refusal
	}
	for name := range args.Inputs {
		if name != "risk" && name != "areas" {
			return reply{Outcome: "invalid_request", Reason: "invalid_value", Field: "inputs", Problems: []object{
				{"field": "inputs", "message": "The preview has no input with one of these names."},
			}}
		}
	}
	report := preview(args).Data
	switch {
	case args.Base != report["base"]:
		return reply{Outcome: "refused", Reason: "stale_revision", Field: "base"}
	case args.ExpectedTip != report["tip"]:
		return reply{Outcome: "refused", Reason: "stale_revision", Field: "expected_tip"}
	case args.Snapshot != snapshot:
		return reply{Outcome: "refused", Reason: "stale_revision", Field: "snapshot"}
	}
	commit, number, problems := newCommit, pullRequest+1, []object{}
	switch {
	case args.Handle == reviewed && len(args.Paths) == 0: // Already published.
		commit, number = head, pullRequest
	case args.Handle == reviewed || len(args.Paths) == 0:
		problems = append(problems, object{"message": "There is nothing to publish."})
	default:
		slices.Sort(args.Paths)
		if !slices.Equal(args.Paths, []string{"docs/new.md", "docs/old.md", "main.go"}) {
			problems = append(problems, object{"field": "paths", "message": "Send all paths of the preview."})
		}
		if args.Title == "" {
			problems = append(problems, object{"field": "title", "message": "A new pull request needs a title."})
		}
		if args.Inputs["risk"] == nil {
			problems = append(problems, object{"field": "risk", "message": "Say what can go wrong."})
		}
	}
	if len(problems) > 0 {
		return reply{Outcome: "refused", Reason: "requirements_not_met", Problems: problems}
	}
	return reply{Outcome: "ok", Data: object{"handle": args.Handle, "base": args.Base, "expected_tip": args.ExpectedTip,
		"snapshot": snapshot, "commit": commit, "remote_tip": commit, "repository": repository, "pull_request": number}}
}

// hold answers for both operations. A real program looks at the forge first, so
// that a repeated request does not place a second hold. This one does not use the
// reason of hold. A real program can publish it on the pull request, or require
// it for a new hold with requirements_not_met. It has no records of releases, so
// a second release_hold of the same hold is ok again, where a real program
// refuses with not_found for hold.
func hold(r request, args arguments) reply {
	if refusal, ok := checkHolder(r, args.Handle); !ok {
		return refusal
	}
	if args.Handle != reviewed || args.Head != head { // Only one workspace is published.
		return reply{Outcome: "refused", Reason: "stale_revision", Field: "head"}
	}
	data := object{"handle": args.Handle, "head": head, "repository": repository, "pull_request": pullRequest, "hold": holdID}
	if r.Operation == "release_hold" {
		if args.Hold != holdID {
			return reply{Outcome: "refused", Reason: "not_found", Field: "hold"}
		}
		data["remaining"] = "none"
	}
	return reply{Outcome: "ok", Data: data}
}

// refresh answers for both operations. A real program fetches the target branch
// and pushes the result if the workspace has a remote branch.
func refresh(r request, args arguments) reply {
	if refusal, ok := checkHolder(r, args.Handle); !ok {
		return refusal
	}
	data := object{"repository": repository, "handle": args.Handle, "base": base, "head": oldBase, "state": "resolving", "paths": []string{"main.go", logo}}
	switch {
	case r.Operation == "resolve" && args.Handle != merging:
		return reply{Outcome: "refused", Reason: "requirements_not_met", Problems: []object{{"message": "No merge is held."}}}
	// A real program also accepts an edit of this file, and refuses if main.go
	// still has conflict markers.
	case args.Step == "complete" && !slices.Equal(args.Keep, []string{logo}):
		return reply{Outcome: "refused", Reason: "requirements_not_met", Problems: []object{
			{"field": "keep", "message": "Only " + logo + " has a conflict without markers. Edit it, or send it in keep."},
		}}
	case r.Operation == "resolve":
		delete(data, "paths")
		if data["state"] = "aborted"; args.Step == "complete" {
			data["state"], data["head"] = "updated", mergeCommit
		}
	case args.Handle != merging: // The target branch has not moved.
		delete(data, "paths")
		if data["state"], data["head"] = "current", base; args.Handle == reviewed {
			data["head"] = head
		}
	}
	return reply{Outcome: "ok", Data: data}
}

// retire removes nothing. A real program records what it keeps before it removes
// the files.
func retire(r request, args arguments) reply {
	if refusal, ok := checkHolder(r, args.Handle); !ok {
		return refusal
	}
	switch {
	case args.Handle == reviewed:
		return reply{Outcome: "refused", Reason: "pull_request_open"}
	case args.Discard == "":
		return reply{Outcome: "refused", Reason: "local_changes"}
	case args.Discard != snapshot:
		return reply{Outcome: "refused", Reason: "stale_revision", Field: "discard"}
	}
	return reply{Outcome: "ok", Data: object{"repository": repository, "handle": args.Handle,
		"kept": []object{{"kind": "archive", "name": "sample-2-20260102"}}}}
}

func preview(args arguments) reply {
	changes, tip, start := []object{}, head, base
	switch args.Handle {
	case reviewed:
	case workspace:
		tip = "absent" // Its branch is not on the forge yet.
		changes = append(changes, object{"status": " M", "path": "main.go"},
			object{"status": "R ", "path": "docs/new.md", "from": "docs/old.md"})
	case merging:
		tip, start = "absent", oldBase
		changes = append(changes, object{"status": "UU", "path": "main.go"}, object{"status": "DU", "path": logo})
	default:
		return reply{Outcome: "refused", Reason: "unknown_workspace"}
	}
	return reply{Outcome: "ok", Data: object{
		"repository": repository, "base": start, "handle": args.Handle, "tip": tip, "snapshot": snapshot, "changes": changes,
		"requirements": []object{{"name": "test", "evidence": "passed"}},
		"inputs": []object{
			{"name": "risk", "description": "What can go wrong, in one sentence.", "required": true},
			{"name": "areas", "description": "The parts of the project that change.", "required": false, "value": []string{"docs"}},
		},
	}}
}
