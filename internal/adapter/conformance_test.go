//go:build unix

package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

var (
	backendPath = flag.String("backend", "", "absolute path of the program that TestConformance checks instead of the example")
	backendRepo = flag.String("repository", "", "repository that the program can read")
	backendPull = flag.Int64("pull-request", 0, "pull request in that repository")
)

// TestConformance checks a backend program. docs/contract.md tells its author
// how to run it. Every request is a read.
func TestConformance(t *testing.T) {
	path, repo, pull := *backendPath, *backendRepo, *backendPull
	if path == "" && repo == "" && pull == 0 {
		path, repo, pull = filepath.Join(t.TempDir(), "backend"), "sample", 7
		if out, err := exec.Command("go", "build", "-o", path, "../../examples/backend").CombinedOutput(); err != nil {
			t.Fatalf("build the example: %v\n%s", err, out)
		}
	} else if path == "" || repo == "" || pull == 0 {
		t.Fatal("-backend, -repository and -pull-request belong together")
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
		{"lanes of one repository", "lanes", fmt.Sprintf(`{"repository":%q}`, repo)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := askRead(t, path, tc.op, tc.args)
			if res.Reason == contract.BackendUnavailable && !supported[tc.op] {
				t.Skip("the program does not support this read")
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
				next := fmt.Sprintf(`%s,"after":%d,"timeout_ms":1}`, pr, data.Cursor)
				if res := askRead(t, path, tc.op, next); res.Outcome != contract.OK {
					t.Errorf("wait after cursor %d: got %+v, want ok", data.Cursor, res)
				}
				// A program can also limit the size of a cursor.
				res := askRead(t, path, tc.op, pr+`,"after":9007199254740991,"timeout_ms":1}`)
				if res != (contract.Response{Version: 1, Outcome: contract.Refused}) &&
					res != (contract.Response{Version: 1, Outcome: contract.Invalid, Reason: contract.InvalidValue, Field: "after"}) {
					t.Errorf("wait after a cursor that does not fit the head: got %+v, want refused without a reason, or invalid_value for after", res)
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
			switch {
			case res.Reason == contract.BackendUnavailable && !supported["status"]:
				t.Skip("the program does not support status")
			case res.Outcome == contract.Refused && res.Reason == contract.NotFound:
			case name == "pull_request" && res.Outcome == contract.Invalid && res.Reason == contract.InvalidValue:
			default:
				t.Errorf("got %+v, want refused with not_found", res)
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
			got := ask(t, path, tc.version, tc.op, "{}")
			want := fmt.Sprintf(`{"version":%d,"outcome":"refused","reason":"backend_unavailable"}`, tc.version)
			if !reflect.DeepEqual(jsonValue(t, got), jsonValue(t, []byte(want))) {
				t.Errorf("got %s, want %s", got, want)
			}
		})
	}
}

// askRead checks the reply to one valid read with the rules of the adapter. It
// also rejects fields that the contract does not define, because the adapter
// drops them silently.
func askRead(t *testing.T, path, op, args string) contract.Response {
	t.Helper()
	raw := ask(t, path, contract.Version, op, args)
	res := contract.Read(t.Context(), func(context.Context, contract.Request) contract.Response {
		return decodeReply(programRequest{Version: contract.Version, Operation: contract.Operation(op)}, raw)
	}, contract.Version, contract.Operation(op), []byte(args))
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
	"state":      `^(open|closed|merged)$`,
	"conclusion": `^(pending|success|failure|canceled|skipped)$`,
	"event":      `^(ci_completed|timeout)$`,
	"holder":     `^(self|other|none)$`,
	"head":       `^([0-9a-f]{40}|[0-9a-f]{64})$`,
	"base":       `^([0-9a-f]{40}|[0-9a-f]{64})$`,
	"repository": `^[a-z0-9][a-z0-9_-]{0,63}$`,
	"handle":     `^[a-z0-9][a-z0-9_-]{0,63}$`,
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
	return "the values do not fit the request or each other, see Results in docs/contract.md"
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
func ask(t *testing.T, path string, version int, op, args string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), readLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
	cmd.Env, cmd.Dir, cmd.WaitDelay = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}, "/", stopGrace
	// A later version of the adapter can add a field.
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"version":%d,"session":"%064d","operation":%q,"arguments":%s,"added_later":{}}`, version, 1, op, args))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %s: %v after %v\nstdout: %s\nstderr: %s", op, args, err, time.Since(start), &stdout, &stderr)
	}
	return stdout.Bytes()
}

func jsonValue(t *testing.T, raw []byte) (v any) {
	t.Helper()
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("not one JSON value: %v: %s", err, raw)
	}
	return v
}
