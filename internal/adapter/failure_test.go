//go:build unix

package adapter

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// wantLine checks for exactly one line, or none. The whole line is fixed, so it
// cannot hold text from the program or the client.
func wantLine(t *testing.T, name, got, want string) {
	t.Helper()
	pattern := `^$`
	if want != "" {
		pattern = `^pr-guard: backend failed: ` + want + ` duration_ms=[0-9]+\n$`
	}
	if !regexp.MustCompile(pattern).MatchString(got) {
		t.Errorf("%s: got %q, want %q", name, got, want)
	}
}

// The marker is in the program's stderr, the arguments and many replies. None of
// it may reach a line.
func TestProgramReplyFailureLines(t *testing.T) {
	const marker = "synthetic-marker"
	reply := strings.Replace(statusReply, `"alpha"`, `"`+marker+`"`, 1)
	other := func(old, new string) string { return `echo '` + strings.Replace(reply, old, new, 1) + `'` }
	for name, tc := range map[string]struct{ script, outcome, cause string }{
		"exit status":        {`echo synthetic-marker; exit 3`, "uncertain", "exit_status status=3"},
		"signal":             {`kill -9 $$`, "uncertain", "exit_status signal=SIGKILL"},
		"signal as a number": {`kill -26 $$`, "uncertain", "exit_status signal=26"},
		"large reply":        {`head -c 1048577 /dev/zero`, "uncertain", "reply_too_large"},
		"large and failed":   {`head -c 1048577 /dev/zero; exit 1`, "uncertain", "exit_status status=1"},
		"no JSON":            {`echo synthetic-marker`, "uncertain", "reply_invalid"},
		"claims a cancel":    {`echo '{"version":1,"outcome":"canceled"}'`, "uncertain", "reply_invalid"},
		"other repository":   {`echo '` + statusReply + `'`, "uncertain", "reply_mismatch"},
		"other version":      {other(`"version":1`, `"version":2`), "uncertain", "reply_mismatch"},
		"refused with data":  {other(`"ok"`, `"refused"`), "uncertain", "reply_mismatch"},
		"unsure with data":   {other(`"ok"`, `"uncertain"`), "uncertain", "reply_mismatch"},
		"unknown outcome":    {other(`"ok"`, `"`+marker+`"`), "uncertain", "reply_mismatch"},

		"success":         {other(``, ``), "ok", ""},
		"own uncertain":   {`echo '{"version":1,"outcome":"uncertain"}'`, "uncertain", ""},
		"own refusal":     {`echo '{"version":1,"outcome":"refused","reason":"backend_unavailable"}'`, "refused", ""},
		"own bad request": {`echo '{"version":1,"outcome":"invalid_request"}'`, "invalid_request", ""},
	} {
		p, _ := testProgram(t, `echo `+marker+` >&2; `+tc.script)
		var lines strings.Builder
		p.Failures = &lines
		ctx, cs := connect(t, NewProgramServer(p))
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "status", Arguments: json.RawMessage(`{"repository":"` + marker + `","pull_request":1}`)})
		if err != nil || r.Meta[outcomeKey] != tc.outcome {
			t.Fatalf("%s: %+v, %v", name, r, err)
		}
		want := ""
		if tc.cause != "" {
			want = "operation=status cause=" + tc.cause
		}
		wantLine(t, name, lines.String(), want)
	}
}

func TestProgramRunFailureLines(t *testing.T) {
	wait := contract.Request{Version: 1, Operation: contract.WaitEvent, PullRequest: 1, TimeoutMS: 60000}
	fill := func(slots chan struct{}) {
		for range cap(slots) {
			slots <- struct{}{}
		}
	}
	stopped := func(p *Program) {
		stop, cancel := context.WithCancel(t.Context())
		cancel()
		p.stop = stop
	}
	short := func(p *Program, ctx context.Context, op contract.Operation) contract.Response {
		return p.call(ctx, programRequest{Version: 1, Operation: op, Arguments: struct{}{}}, 300*time.Millisecond)
	}
	for name, tc := range map[string]struct {
		script string
		ask    func(*Program) contract.Response
		want   contract.Outcome
		line   string
	}{
		"start": {``, func(p *Program) contract.Response {
			os.Chmod(p.path, 0o600)
			return p.Read(t.Context(), statusRequest)
		}, contract.Refused, "operation=status cause=start_failed"},
		"programs": {``, func(p *Program) contract.Response {
			fill(p.slots)
			return p.Read(t.Context(), statusRequest)
		}, contract.Refused, "operation=status cause=program_limit"},
		"waits": {``, func(p *Program) contract.Response {
			fill(p.waits)
			return p.Read(t.Context(), wait)
		}, contract.Refused, "operation=wait_event cause=wait_limit"},
		"time limit": {`exec sleep 60`, func(p *Program) contract.Response {
			return short(p, t.Context(), contract.Status)
		}, contract.Uncertain, "operation=status cause=time_limit"},
		"time limit, then success": {`trap 'exit 0' TERM; sleep 60 & wait`, func(p *Program) contract.Response {
			return short(p, t.Context(), contract.Status)
		}, contract.Uncertain, "operation=status cause=time_limit"},
		"write without caller": {`exit 3`, func(p *Program) contract.Response {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return short(p, ctx, contract.OpPrepare)
		}, contract.Uncertain, "operation=prepare cause=exit_status status=3"},

		"canceled read": {`exec sleep 60`, func(p *Program) contract.Response {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(100*time.Millisecond, cancel)
			return p.Read(ctx, statusRequest)
		}, contract.Canceled, ""},
		"stopping adapter": {`exec sleep 60`, func(p *Program) contract.Response {
			stop, cancel := context.WithCancel(t.Context())
			p.stop = stop
			time.AfterFunc(100*time.Millisecond, cancel)
			return p.Read(t.Context(), statusRequest)
		}, contract.Canceled, ""},
		"stopped, no slot": {``, func(p *Program) contract.Response {
			stopped(p)
			fill(p.slots)
			return p.Read(t.Context(), statusRequest)
		}, contract.Refused, ""},
	} {
		p, _ := testProgram(t, tc.script)
		var lines strings.Builder
		p.Failures = &lines
		if r := tc.ask(p); r.Outcome != tc.want {
			t.Errorf("%s: %+v", name, r)
		}
		wantLine(t, name, lines.String(), tc.line)
	}
}

// The race detector finds a line that is written without the lock.
func TestProgramFailureLinesTogether(t *testing.T) {
	p, _ := testProgram(t, `exit 1`)
	var lines strings.Builder
	p.Failures = &lines
	done := make(chan struct{})
	for range maxPrograms {
		go func() { p.Read(context.Background(), statusRequest); done <- struct{}{} }()
	}
	for range maxPrograms {
		<-done
	}
	got := strings.SplitAfter(lines.String(), "\n")
	if len(got) != maxPrograms+1 {
		t.Fatalf("got %q", lines.String())
	}
	for _, line := range got[:maxPrograms] {
		wantLine(t, "together", line, "operation=status cause=exit_status status=1")
	}
}
