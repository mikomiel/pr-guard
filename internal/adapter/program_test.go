//go:build unix

package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// testProgram writes a shell script and returns its directory, "$d" in the script.
func testProgram(t *testing.T, script string) (*Program, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "program")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nd='"+dir+"'\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := NewProgram(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	return p, dir
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// ended reports whether the process in a file, written by a script, is gone.
func ended(t *testing.T, file string) bool {
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return syscall.Kill(pid, 0) == syscall.ESRCH
}

func exists(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}

var statusRequest = contract.Request{Version: 1, Operation: contract.Status, PullRequest: 1}

const statusReply = `{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"alpha","pull_request":1,"head":"` + exampleHead + `","conclusion":"failure"}}`

func TestNewProgram(t *testing.T) {
	p, dir := testProgram(t, "")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(p.path, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for path, want := range map[string]bool{p.path: true, link: true, dir: false, "program": false, "": false, "/dev/null": false, p.path + "x": false} {
		if _, err := NewProgram(t.Context(), path); (err == nil) != want {
			t.Errorf("%q: %v", path, err)
		}
	}
}

// Every read reaches the program as one documented request, and its reply comes
// back over MCP.
func TestProgramReads(t *testing.T) {
	t.Setenv("SYNTHETIC_MARKER", "1")
	p, dir := testProgram(t, `sleep 0.2; cat > "$d/request"; echo "$PWD $PATH ${SYNTHETIC_MARKER-unset}" > "$d/env"; cat "$d/reply"; echo synthetic-marker >&2`)
	ctx, cs := connect(t, NewProgramServer(p))
	var session string
	for _, tc := range []struct{ name, args string }{
		{"lanes", `{}`},
		{"lanes", `{"repository":"alpha"}`},
		{"status", `{"pull_request":1}`},
		{"publish_requirements", `{"pull_request":1}`},
		{"workflow_status", `{"pull_request":1}`},
		{"ci_status", `{"repository":"alpha","pull_request":1}`},
		{"wait_event", `{"pull_request":1,"after":0,"timeout_ms":100}`},
		{"wait_event", `{"pull_request":1,"after":0,"timeout_ms":100,"until":"settled"}`},
	} {
		want := contract.Read(ctx, otherBackend("alpha"), 1, contract.Operation(tc.name), []byte(tc.args))
		reply, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "reply"), reply, 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: json.RawMessage(tc.args)})
		if err != nil || r.IsError {
			t.Fatalf("%s: %+v, %v", tc.name, r, err)
		}
		var got struct{ Session string }
		var data [2]any
		for i, v := range []any{r.StructuredContent, want.Data} {
			raw, _ := json.Marshal(v)
			if err := json.Unmarshal(raw, &data[i]); err != nil {
				t.Fatal(err)
			}
		}
		if !reflect.DeepEqual(data[0], data[1]) {
			t.Errorf("%s: got %v, want %v", tc.name, data[0], data[1])
		}
		request, err := os.ReadFile(filepath.Join(dir, "request"))
		if err != nil {
			t.Fatal(err)
		}
		if json.Unmarshal(request, &got) != nil || len(got.Session) != 64 || (session != "" && got.Session != session) {
			t.Fatalf("%s: unexpected session in %s", tc.name, request)
		}
		session = got.Session
		if want := `{"version":1,"session":"` + session + `","client":"example","operation":"` + tc.name + `","arguments":` + tc.args + `}`; string(request) != want {
			t.Errorf("got request %s, want %s", request, want)
		}
		if raw, err := json.Marshal(r); err != nil || strings.Contains(string(raw), session) || strings.Contains(string(raw), "synthetic-marker") {
			t.Errorf("%s: result repeats private data: %s, %v", tc.name, raw, err)
		}
	}
	if env, err := os.ReadFile(filepath.Join(dir, "env")); string(env) != "/ /usr/local/bin:/usr/bin:/bin unset\n" {
		t.Errorf("unexpected directory or environment, %v", err)
	}
	// Without a connection there is no label.
	p.Read(ctx, statusRequest)
	if request, err := os.ReadFile(filepath.Join(dir, "request")); err != nil || strings.Contains(string(request), "session") || strings.Contains(string(request), "client") {
		t.Errorf("request %s, %v", request, err)
	}
}

func TestProgramClientName(t *testing.T) {
	p, dir := testProgram(t, `cat > "$d/request"; echo '`+statusReply+`'`)
	s := NewProgramServer(p)
	long := strings.Repeat("a", 100)
	for _, protocol := range []string{"2025-06-18", "2026-07-28"} {
		for name, want := range map[string]string{"Example/1 (agent)": "Example/1 (agent)", long: long, long + "a": "", "a\nb": "", "\u017c": "", "": ""} {
			ct, st := mcp.NewInMemoryTransports()
			ss, err := s.Connect(t.Context(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			cs, err := mcp.NewClient(&mcp.Implementation{Name: name, Version: "1"}, nil).Connect(t.Context(), ct, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "status", Arguments: json.RawMessage(`{"pull_request":1}`)}); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "request"))
			if err != nil {
				t.Fatal(err)
			}
			var got struct{ Client *string }
			if err := json.Unmarshal(raw, &got); err != nil || (got.Client == nil) != (want == "") || (got.Client != nil && *got.Client != want) {
				t.Errorf("%s, name %q: got %s, %v", protocol, name, raw, err)
			}
			cs.Close()
			ss.Close()
		}
	}
}

func TestProgramReplies(t *testing.T) {
	read := func(p *Program, r contract.Request) contract.Response {
		args, _ := json.Marshal(pullInput{Repository: r.Repository, PullRequest: r.PullRequest})
		return contract.Read(t.Context(), p.Read, r.Version, r.Operation, args)
	}
	for name, tc := range map[string]struct{ script, want string }{
		"ok":          {`echo '` + statusReply + `'`, "ok"},
		"added field": {`echo '` + strings.Replace(statusReply, `"data":{`, `"extra":1,"data":{"extra":1,`, 1) + `'`, "ok"},
		"other case": {`echo '` + strings.NewReplacer(`"ok",`, `"ok","Outcome":"refused",`, `"failure"`, `"failure","Conclusion":"success"`,
			`"synthetic":false`, `"synthetic":false,"Synthetic":true`).Replace(statusReply) + `'`, "ok"},
		"repeated outcome":  {`echo '` + strings.Replace(statusReply, `"outcome"`, `"outcome":"refused","outcome"`, 1) + `'`, "uncertain"},
		"repeated data":     {`echo '` + strings.Replace(statusReply, `"data"`, `"data":{},"data"`, 1) + `'`, "uncertain"},
		"repeated value":    {`echo '` + strings.Replace(statusReply, `"conclusion"`, `"conclusion":"success","conclusion"`, 1) + `'`, "uncertain"},
		"unread request":    {`exec <&-; echo '` + statusReply + `'`, "ok"},
		"refused":           {`echo '{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}'`, "refused not_found pull_request"},
		"null data":         {`echo '{"version":1,"outcome":"refused","reason":"not_found","data":null}'`, "refused not_found"},
		"unknown reason":    {`echo '{"version":1,"outcome":"refused","reason":"synthetic-marker"}'`, "refused"},
		"unsupported":       {`echo '{"version":1,"outcome":"refused","reason":"backend_unavailable"}'`, "refused backend_unavailable"},
		"claims a cancel":   {`echo '{"version":1,"outcome":"canceled"}'`, "uncertain"},
		"refused with data": {`echo '` + strings.Replace(statusReply, `"ok"`, `"refused"`, 1) + `'`, "uncertain"},
		"other version":     {`echo '` + strings.Replace(statusReply, `"version":1`, `"version":2`, 1) + `'`, "uncertain"},
		"missing field":     {`echo '` + strings.Replace(statusReply, `"synthetic":false,`, ``, 1) + `'`, "uncertain"},
		"other request":     {`echo '` + strings.Replace(statusReply, `"pull_request":1`, `"pull_request":2`, 1) + `'`, "uncertain"},
		"no reply":          {``, "uncertain"},
		"broken reply":      {`echo '{'`, "uncertain"},
		"two replies":       {`echo '` + statusReply + statusReply + `'`, "uncertain"},
		"oversized reply":   {`echo '` + statusReply + `'; head -c 1048576 /dev/zero | tr '\0' ' '`, "uncertain"},
		"failure exit":      {`echo '` + statusReply + `'; exit 1`, "uncertain"},
		"crash":             {`echo '` + statusReply + `'; kill -9 $$`, "uncertain"},
	} {
		p, _ := testProgram(t, tc.script)
		r := read(p, statusRequest)
		if got := strings.TrimSpace(string(r.Outcome) + " " + string(r.Reason) + " " + r.Field); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
		if sum, ok := r.Data.(contract.CheckSummary); ok && (sum.Synthetic || sum.Conclusion != contract.ConclusionFailure) {
			t.Errorf("%s: changed to %+v", name, sum)
		}
	}

	for _, reason := range []contract.Reason{contract.UnknownWorkspace, contract.NotHolder, contract.Held, contract.Busy, contract.Unresolved} {
		p, _ := testProgram(t, `echo '{"version":1,"outcome":"refused","reason":"`+string(reason)+`"}'`)
		if r := read(p, statusRequest); r.Outcome != contract.Refused || r.Reason != reason {
			t.Errorf("%s: got %+v", reason, r)
		}
	}
	const lane = `{"handle":"work-1","repository":"alpha","base":"` + exampleHead + `","created_at":"2026-01-02T03:04:05Z","holder":"self","unresolved":true,"pull_request":1,"head":"` + exampleHead + `"}`
	for lanes, want := range map[string]contract.Outcome{
		"":   contract.OK, // A backend without workspaces.
		lane: contract.OK,
		strings.Replace(lane, `"holder":"self",`, "", 1):   contract.Uncertain,
		strings.Replace(lane, `"unresolved":true,`, "", 1): contract.Uncertain,
	} {
		p, _ := testProgram(t, `echo '{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":["alpha"],"lanes":[`+lanes+`]}}'`)
		r := contract.Read(t.Context(), p.Read, 1, contract.Lanes, []byte(`{}`))
		if r.Outcome != want {
			t.Errorf("lanes [%s]: got %+v, want %s", lanes, r, want)
		}
		if list, ok := r.Data.(contract.LaneList); ok && lanes != "" {
			if raw, err := json.Marshal(list.Lanes); string(raw) != "["+lane+"]" {
				t.Errorf("lanes changed to %s, %v", raw, err)
			}
		}
	}

	p, dir := testProgram(t, `touch "$d/started"`)
	if r := p.run(t.Context(), programRequest{Arguments: strings.Repeat("a", maxMessage)}); r.Outcome != contract.Invalid || r.Reason != contract.ArgumentsTooLarge || exists(filepath.Join(dir, "started")) {
		t.Errorf("oversized request: %+v", r)
	}
	if err := os.Chmod(p.path, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := read(p, statusRequest); r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable {
		t.Errorf("no permission to execute: %+v", r)
	}
}

func TestProgramStderr(t *testing.T) {
	p, _ := testProgram(t, `head -c 200000 /dev/zero >&2; echo '`+statusReply+`'`)
	var diag strings.Builder
	p.Stderr = &diag
	if r := p.Read(t.Context(), statusRequest); r.Outcome != contract.OK || diag.Len() != maxStderr {
		t.Errorf("%+v, %d bytes", r, diag.Len())
	}
}

// Nothing of the group survives, and nothing is waited for longer than needed.
func TestProgramStops(t *testing.T) {
	const child = `(trap '' TERM; exec sleep 60) & echo $! > "$d/new"; mv "$d/new" "$d/child"; `
	for name, tc := range map[string]struct {
		script string
		limit  time.Duration
		stop   bool
		want   contract.Outcome
	}{
		"leftover child": {child + `echo '` + statusReply + `'`, time.Minute, false, contract.OK},
		"time limit":     {child + `wait`, 300 * time.Millisecond, false, contract.Uncertain},
		"canceled":       {`sleep 60 & echo $! > "$d/new"; mv "$d/new" "$d/child"; wait`, time.Minute, true, contract.Canceled},
		"ignored signal": {`trap '' TERM; ` + child + `wait`, time.Minute, true, contract.Canceled},
		"wrapper": {`(trap 'sleep 0.3; touch "$d/clean"; exit' TERM; sh -c 'echo $PPID' > "$d/new"; mv "$d/new" "$d/child"
			while :; do sleep 0.05; done); exit 1`, time.Minute, true, contract.Canceled},
	} {
		p, dir := testProgram(t, tc.script)
		file := filepath.Join(dir, "child")
		ctx, cancel := context.WithTimeout(t.Context(), tc.limit)
		defer cancel()
		if tc.stop {
			go func() {
				for !exists(file) {
					time.Sleep(time.Millisecond)
				}
				cancel()
			}()
		}
		start := time.Now()
		r := p.run(ctx, programRequest{Version: 1, Operation: contract.Status, Arguments: pullInput{PullRequest: 1}})
		if took := time.Since(start); r.Outcome != tc.want || took > stopGrace+3*time.Second || ((name == "leftover child" || name == "canceled") && took > stopGrace*3/4) {
			t.Errorf("%s: %+v after %v", name, r, took)
		}
		eventually(t, name+": child still runs", func() bool { return ended(t, file) })
		if name == "wrapper" && !exists(filepath.Join(dir, "clean")) {
			t.Error("the program behind a wrapper had no time to stop")
		}
	}
}

// The adapter cannot stop a process that left the group, but does not wait for
// it either.
func TestProgramEscape(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs setsid and /proc")
	}
	// The program itself must lead a session, so that it has no terminal.
	p, dir := testProgram(t, `read -r _ _ _ _ _ sid _ < /proc/$$/stat; [ "$sid" = $$ ] || exit 1
		setsid sh -c 'echo $$ > "$0/new"; mv "$0/new" "$0/child"; exec sleep 60' "$d" &
		while [ ! -e "$d/child" ]; do sleep 0.01; done; echo '`+statusReply+`'`)
	start := time.Now()
	r := p.Read(t.Context(), statusRequest)
	if took := time.Since(start); r.Outcome != contract.OK || took > stopGrace+3*time.Second || len(p.slots) != 0 {
		t.Errorf("%+v after %v, %d slots in use", r, took, len(p.slots))
	}
	file := filepath.Join(dir, "child")
	if ended(t, file) {
		t.Error("the child did not leave the group")
	}
	raw, _ := os.ReadFile(file)
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// The literal values are those of docs/contract.md.
func TestTimeLimits(t *testing.T) {
	for op, want := range map[contract.Operation]time.Duration{
		contract.Status: 5 * time.Minute, contract.Lanes: 5 * time.Minute, contract.PublishRequirements: 5 * time.Minute,
		contract.WorkflowStatus: 5 * time.Minute, contract.CIStatus: 5 * time.Minute, contract.OpPreview: 5 * time.Minute,
		contract.WaitEvent: 3 * time.Minute, contract.OpRelease: 5 * time.Second,
		contract.OpPrepare: 10 * time.Minute, contract.OpClaim: 10 * time.Minute,
		contract.OpHold: 10 * time.Minute, contract.OpReleaseHold: 10 * time.Minute,
		contract.OpRefresh: 10 * time.Minute, contract.OpResolve: 10 * time.Minute, contract.OpRetire: 10 * time.Minute,
		contract.OpPublish: 10 * time.Minute,
	} {
		if got := timeLimit(op, 2*time.Minute); got != want {
			t.Errorf("%s: got %s, want %s", op, got, want)
		}
	}
	if maxPrograms != 16 || maxWaits != 8 {
		t.Errorf("got %d programs and %d waits, want 16 and 8", maxPrograms, maxWaits)
	}
}

func TestProgramLimits(t *testing.T) {
	p, dir := testProgram(t, `case "$(cat)" in *wait_event*) touch "$d/$$"; exec sleep 60;; esac; echo '`+statusReply+`'`)
	stop, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.stop = stop
	wait := contract.Request{Version: 1, Operation: contract.WaitEvent, PullRequest: 1, TimeoutMS: 60000}
	done := make(chan contract.Outcome, maxWaits)
	for range maxWaits {
		go func() { done <- p.Read(context.Background(), wait).Outcome }()
	}
	eventually(t, "waits did not start", func() bool { return len(p.waits) == maxWaits && len(p.slots) == maxWaits })
	if r := p.Read(t.Context(), wait); r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable {
		t.Errorf("too many waits: %+v", r)
	}
	if r := p.Read(t.Context(), statusRequest); r.Outcome != contract.OK {
		t.Errorf("waits block a read: %+v", r)
	}
	for range maxPrograms - maxWaits {
		p.slots <- struct{}{}
	}
	if r := p.Read(t.Context(), statusRequest); r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable {
		t.Errorf("too many programs: %+v", r)
	}
	for range maxPrograms - maxWaits {
		<-p.slots
	}
	eventually(t, "waits did not run", func() bool { files, _ := os.ReadDir(dir); return len(files) == maxWaits+1 })
	cancel() // The adapter was told to stop.
	for range maxWaits {
		if got := <-done; got != contract.Canceled {
			t.Errorf("stopped wait: %s", got)
		}
	}
	if len(p.waits) != 0 || len(p.slots) != 0 {
		t.Error("a finished program keeps its slot")
	}
	if r := p.Read(t.Context(), statusRequest); r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable {
		t.Errorf("read after the stop: %+v", r)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
