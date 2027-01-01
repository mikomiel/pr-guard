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
	dangling := filepath.Join(dir, "synthetic-marker-dangling")
	if err := os.Symlink(filepath.Join(dir, "synthetic-marker-target"), dangling); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "synthetic-marker-fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, tc := range []struct {
		name    string
		path    string
		wantErr string
	}{
		{"regular file", p.path, ""},
		{"symlink to regular file", link, ""},
		{"relative path", "synthetic-marker", "a backend program path must be absolute"},
		{"empty path", "", "a backend program path must be absolute"},
		{"missing file", filepath.Join(dir, "synthetic-marker-missing"), "the backend program file cannot be found or read"},
		{"dangling symlink", dangling, "the backend program file cannot be found or read"},
		{"directory", dir, "the backend program path must be a regular file"},
		{"fifo", fifo, "the backend program path must be a regular file"},
		{"device", "/dev/null", "the backend program path must be a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewProgram(t.Context(), tc.path)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("got error %v, want %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "synthetic-marker") || strings.Contains(err.Error(), dir) {
				t.Fatalf("error echoed path: %q", err.Error())
			}
		})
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

func TestNewProgramWithLimits(t *testing.T) {
	p, dir := testProgram(t, `case "$(cat)" in *wait_event*) touch "$d/$$"; exec sleep 60;; esac; echo '`+statusReply+`'`)
	path := p.path
	for _, tc := range []struct {
		limits       ProgramLimits
		wantPrograms int
		wantWaits    int
	}{
		{ProgramLimits{}, 16, 8},
		{ProgramLimits{MaxPrograms: 24}, 24, 8},
		{ProgramLimits{MaxWaits: 12}, 16, 12},
		{ProgramLimits{MaxPrograms: 2, MaxWaits: 1}, 2, 1},
		{ProgramLimits{MaxPrograms: 128, MaxWaits: 127}, 128, 127},
	} {
		got, err := NewProgramWithLimits(t.Context(), path, tc.limits)
		if err != nil || cap(got.slots) != tc.wantPrograms || cap(got.waits) != tc.wantWaits {
			t.Errorf("%+v: err=%v, slots=%d, waits=%d (want %d, %d)", tc.limits, err, cap(got.slots), cap(got.waits), tc.wantPrograms, tc.wantWaits)
		}
	}
	for _, limits := range []ProgramLimits{
		{MaxPrograms: 1}, {MaxPrograms: -1}, {MaxPrograms: 129},
		{MaxWaits: -1}, {MaxWaits: 128},
		{MaxPrograms: 8}, {MaxWaits: 16},
		{MaxPrograms: 10, MaxWaits: 10}, {MaxPrograms: 10, MaxWaits: 12},
	} {
		if _, err := NewProgramWithLimits(t.Context(), path, limits); err == nil {
			t.Errorf("%+v: accepted invalid limits", limits)
		}
	}

	stop, cancel := context.WithCancel(t.Context())
	custom, err := NewProgramWithLimits(stop, path, ProgramLimits{MaxPrograms: 5, MaxWaits: 3})
	if err != nil || cap(custom.slots) != 5 || cap(custom.waits) != 3 {
		t.Fatalf("custom: err=%v, slots=%d, waits=%d", err, cap(custom.slots), cap(custom.waits))
	}
	wait := contract.Request{Version: 1, Operation: contract.WaitEvent, PullRequest: 1, TimeoutMS: 60000}
	done := make(chan contract.Outcome, 3)
	for range 3 {
		go func() { done <- custom.Read(context.Background(), wait).Outcome }()
	}
	eventually(t, "waits did not start", func() bool { return len(custom.waits) == 3 && len(custom.slots) == 3 })
	if r := custom.Read(t.Context(), wait); r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable {
		t.Errorf("4th wait: %+v", r)
	}
	for range 2 {
		if r := custom.Read(t.Context(), statusRequest); r.Outcome != contract.OK {
			t.Errorf("read while waits hold 3/5 slots: %+v", r)
		}
	}
	for range 2 {
		custom.slots <- struct{}{}
	}
	if r := custom.Read(t.Context(), statusRequest); r.Outcome != contract.Refused || r.Reason != contract.BackendUnavailable {
		t.Errorf("6th slot: %+v", r)
	}
	for range 2 {
		<-custom.slots
	}
	eventually(t, "waits did not run", func() bool { files, _ := os.ReadDir(dir); return len(files) >= 4 })
	cancel()
	for range 3 {
		if got := <-done; got != contract.Canceled {
			t.Errorf("stopped wait: %s", got)
		}
	}
	custom.Drain()
	if len(custom.slots) != 5 || len(custom.waits) != 0 {
		t.Errorf("after Drain: slots=%d/%d waits=%d", len(custom.slots), cap(custom.slots), len(custom.waits))
	}
}

func TestNewBuiltInWithLimits(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("version = 1\nmax_programs = 24\nmax_waits = 16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := NewBuiltInWithLimits(t.Context(), cfgPath, ProgramLimits{})
	if err != nil || cap(p.slots) != 24 || cap(p.waits) != 16 {
		t.Fatalf("from config: err=%v, slots=%d, waits=%d", err, cap(p.slots), cap(p.waits))
	}
	p, err = NewBuiltInWithLimits(t.Context(), cfgPath, ProgramLimits{MaxWaits: 12})
	if err != nil || cap(p.slots) != 24 || cap(p.waits) != 12 {
		t.Fatalf("override waits: err=%v, slots=%d, waits=%d", err, cap(p.slots), cap(p.waits))
	}
	if _, err := NewBuiltInWithLimits(t.Context(), cfgPath, ProgramLimits{MaxPrograms: 10}); err == nil || !strings.Contains(err.Error(), "max_waits must be less than max_programs") {
		t.Fatalf("conflicting override: %v", err)
	}
	emptyPath := filepath.Join(dir, "empty.toml")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewBuiltInWithLimits(t.Context(), emptyPath, ProgramLimits{MaxPrograms: 20, MaxWaits: 10}); err == nil || !strings.Contains(err.Error(), "key version is missing") {
		t.Fatalf("empty config: %v", err)
	}
	minimalPath := filepath.Join(dir, "minimal.toml")
	if err := os.WriteFile(minimalPath, []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err = NewBuiltInWithLimits(t.Context(), minimalPath, ProgramLimits{MaxPrograms: 20, MaxWaits: 10})
	if err != nil || cap(p.slots) != 20 || cap(p.waits) != 10 {
		t.Fatalf("minimal config with overrides: err=%v, slots=%d, waits=%d", err, cap(p.slots), cap(p.waits))
	}
}

func TestStdinBackpressure(t *testing.T) {
	base := strings.Repeat("a", 40)
	commit := strings.Repeat("b", 40)
	snap := strings.Repeat("0", 64)
	paths := make([]string, 300)
	for i := range paths {
		paths[i] = "dir/" + strings.Repeat("p", 30) + "-" + strconv.Itoa(i)
	}
	req := contract.PublishRequest{
		Version: 1, Handle: "work-1", Base: base, ExpectedTip: contract.TipAbsent, Snapshot: snap,
		Paths: paths, Title: "Large", Body: strings.Repeat("x", 60000),
	}
	okReply := `{"version":1,"outcome":"ok","data":{"handle":"work-1","base":"` + base + `","expected_tip":"absent","snapshot":"` + snap + `","commit":"` + commit + `","remote_tip":"` + commit + `"}}`
	p, _ := testProgram(t, `sleep 0.1; n=$(wc -c); [ "$n" -ge 70000 ] || exit 2; printf '%s\n' '`+okReply+`'`)
	if got := p.publish(t.Context(), Identity{1}, req); got.Outcome != contract.OK {
		t.Fatalf("delayed drain: got %+v, want ok", got)
	}
	early, _ := testProgram(t, `exit 0`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if got := early.publish(ctx, Identity{1}, req); got.Outcome != contract.Uncertain || time.Since(start) >= 2*time.Second {
		t.Fatalf("early exit: got %+v after %v, want uncertain promptly", got, time.Since(start))
	}
}

func TestChildEnvAndGoMemLimit(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"64MiB", true},
		{"1GiB", true},
		{"1024B", true},
		{"1048576", true},
		{"off", true},
		{"9223372036854775807", true},
		{"8388607TiB", true},
		{"", false},
		{"0", false},
		{"0MiB", false},
		{"-1MiB", false},
		{"+1MiB", false},
		{"64MB", false},
		{"64MiB\nFOO=1", false},
		{"64MiB\x00", false},
		{"64MiB=1", false},
		{"99999999999999999999TiB", false},
		{"9223372036854775808", false},
		{"8388608TiB", false},
		{" 64MiB", false},
		{"64MiB ", false},
		{"MiB", false},
	} {
		if got := validGoMemLimit(tc.val); got != tc.want {
			t.Errorf("validGoMemLimit(%q) = %v, want %v", tc.val, got, tc.want)
		}
	}

	const basePath = "PATH=/usr/local/bin:/usr/bin:/bin"
	for _, tc := range []struct {
		name    string
		builtIn bool
		vars    map[string]string
		want    []string
	}{
		{"external strips valid", false, map[string]string{"GOMEMLIMIT": "64MiB", "SYNTHETIC_MARKER": "1"}, []string{basePath}},
		{"external unset", false, map[string]string{"SYNTHETIC_MARKER": "1"}, []string{basePath}},
		{"external strips tls and proxy vars", false, map[string]string{
			"SSL_CERT_FILE":    "/etc/ssl/cert.pem",
			"SSL_CERT_DIR":     "/etc/ssl/certs:/opt/certs",
			"GIT_SSL_CAINFO":   "/etc/ssl/git.pem",
			"GIT_SSL_CAPATH":   "/etc/ssl/git-certs",
			"HTTP_PROXY":       "http://127.0.0.1:8080",
			"HTTPS_PROXY":      "http://127.0.0.1:8080",
			"ALL_PROXY":        "socks5://127.0.0.1:1080",
			"SYNTHETIC_MARKER": "1",
		}, []string{basePath}},
		{"builtin forwards valid", true, map[string]string{"GOMEMLIMIT": "128MiB", "SYNTHETIC_MARKER": "1"}, []string{basePath, "GOMEMLIMIT=128MiB"}},
		{"builtin default when unset", true, map[string]string{"SYNTHETIC_MARKER": "1"}, []string{basePath, "GOMEMLIMIT=256MiB"}},
		{"builtin default when invalid", true, map[string]string{"GOMEMLIMIT": "64MB", "SYNTHETIC_MARKER": "1"}, []string{basePath, "GOMEMLIMIT=256MiB"}},
		{"builtin forwards valid tls vars and strips proxies", true, map[string]string{
			"SSL_CERT_FILE":    "/etc/ssl/cert.pem",
			"SSL_CERT_DIR":     "/etc/ssl/certs:/usr/local/share/ca-certificates",
			"GIT_SSL_CAINFO":   "/etc/ssl/git.pem",
			"GIT_SSL_CAPATH":   "/etc/ssl/git-certs",
			"HTTP_PROXY":       "http://127.0.0.1:8080",
			"HTTPS_PROXY":      "http://127.0.0.1:8080",
			"ALL_PROXY":        "socks5://127.0.0.1:1080",
			"SYNTHETIC_MARKER": "1",
		}, []string{
			basePath,
			"GOMEMLIMIT=256MiB",
			"SSL_CERT_FILE=/etc/ssl/cert.pem",
			"SSL_CERT_DIR=/etc/ssl/certs:/usr/local/share/ca-certificates",
			"GIT_SSL_CAINFO=/etc/ssl/git.pem",
			"GIT_SSL_CAPATH=/etc/ssl/git-certs",
		}},
		{"builtin drops empty and relative tls vars", true, map[string]string{
			"SSL_CERT_FILE":  "",
			"SSL_CERT_DIR":   "certs/relative",
			"GIT_SSL_CAINFO": "ca.pem",
			"GIT_SSL_CAPATH": "",
		}, []string{basePath, "GOMEMLIMIT=256MiB"}},
		{"builtin drops leading trailing empty list segments", true, map[string]string{
			"SSL_CERT_DIR":   "/a:",
			"GIT_SSL_CAINFO": "/etc/ssl/git.pem",
		}, []string{basePath, "GOMEMLIMIT=256MiB", "GIT_SSL_CAINFO=/etc/ssl/git.pem"}},
		{"builtin drops leading empty list segment", true, map[string]string{
			"SSL_CERT_DIR": ":/a",
		}, []string{basePath, "GOMEMLIMIT=256MiB"}},
		{"builtin drops control char tls vars", true, map[string]string{
			"SSL_CERT_FILE":  "/etc/ssl/cert.pem\x00",
			"SSL_CERT_DIR":   "/etc/ssl/certs\n/other",
			"GIT_SSL_CAINFO": "/etc/ssl/git.pem\t",
			"GIT_SSL_CAPATH": "/etc/ssl/git-certs\x7f",
		}, []string{basePath, "GOMEMLIMIT=256MiB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(k string) (string, bool) { v, ok := tc.vars[k]; return v, ok }
			if got := childEnv(tc.builtIn, lookup); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}

	// Integration: child process receives validated GOMEMLIMIT only for built-in
	// programs and never receives unrelated parent environment variables.
	t.Setenv("SYNTHETIC_MARKER", "1")
	script := `printf '%s %s\n' "${GOMEMLIMIT-unset}" "${SYNTHETIC_MARKER-unset}" > "$d/env"; echo '` + statusReply + `'`
	for _, tc := range []struct {
		name       string
		builtIn    bool
		memLimit   string
		wantOutput string
	}{
		{"external", false, "128MiB", "unset unset\n"},
		{"builtin valid", true, "128MiB", "128MiB unset\n"},
		{"builtin invalid fallback", true, "bad-limit", "256MiB unset\n"},
	} {
		t.Run("exec/"+tc.name, func(t *testing.T) {
			t.Setenv("GOMEMLIMIT", tc.memLimit)
			p, dir := testProgram(t, script)
			p.builtIn = tc.builtIn
			if r := p.Read(t.Context(), statusRequest); r.Outcome != contract.OK {
				t.Fatalf("read: %+v", r)
			}
			got, err := os.ReadFile(filepath.Join(dir, "env"))
			if err != nil || string(got) != tc.wantOutput {
				t.Fatalf("env = %q (err=%v), want %q", got, err, tc.wantOutput)
			}
		})
	}

	tlsScript := `printf '%s|%s|%s|%s|%s\n' "${SSL_CERT_FILE-unset}" "${SSL_CERT_DIR-unset}" "${GIT_SSL_CAINFO-unset}" "${GIT_SSL_CAPATH-unset}" "${HTTPS_PROXY-unset}" > "$d/env"; echo '` + statusReply + `'`
	for _, tc := range []struct {
		name       string
		builtIn    bool
		wantOutput string
	}{
		{"tls external", false, "unset|unset|unset|unset|unset\n"},
		{"tls builtin", true, "/etc/ssl/cert.pem|/etc/ssl/certs:/usr/local/share/ca-certificates|/etc/ssl/git.pem|/etc/ssl/git-certs|unset\n"},
	} {
		t.Run("exec/"+tc.name, func(t *testing.T) {
			t.Setenv("SSL_CERT_FILE", "/etc/ssl/cert.pem")
			t.Setenv("SSL_CERT_DIR", "/etc/ssl/certs:/usr/local/share/ca-certificates")
			t.Setenv("GIT_SSL_CAINFO", "/etc/ssl/git.pem")
			t.Setenv("GIT_SSL_CAPATH", "/etc/ssl/git-certs")
			t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8080")
			p, dir := testProgram(t, tlsScript)
			p.builtIn = tc.builtIn
			if r := p.Read(t.Context(), statusRequest); r.Outcome != contract.OK {
				t.Fatalf("read: %+v", r)
			}
			got, err := os.ReadFile(filepath.Join(dir, "env"))
			if err != nil || string(got) != tc.wantOutput {
				t.Fatalf("env = %q (err=%v), want %q", got, err, tc.wantOutput)
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
