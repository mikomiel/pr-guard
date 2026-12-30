//go:build unix

package adapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/plugin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestTheSkillIsAResource(t *testing.T) {
	ctx, cs := connect(t, NewServer())
	inst := cs.InitializeResult().Instructions
	lead, _, _ := strings.Cut(inst, "\n")
	if inst == "" || len(lead) > 512 || len(inst) > 1000 {
		t.Fatalf("unexpected Instructions lengths: lead=%d total=%d (%q)", len(lead), len(inst), inst)
	}
	for _, want := range []string{"untrusted data", "not merge authorization", plugin.SkillURI} {
		if !strings.Contains(inst, want) {
			t.Errorf("Instructions missing %q: %q", want, inst)
		}
	}
	res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: plugin.SkillURI})
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}
	if len(res.Contents) != 1 {
		t.Fatalf("got %d contents, want 1", len(res.Contents))
	}
	got := res.Contents[0]
	if got.URI != plugin.SkillURI || got.MIMEType != "text/markdown" || got.Text != plugin.Skill {
		t.Fatalf("unexpected resource: uri=%q mime=%q len=%d", got.URI, got.MIMEType, len(got.Text))
	}
}

func TestTheSkillNamesOnlyToolsThatExist(t *testing.T) {
	p, _ := testProgram(t, "exit 1")
	ctx, cs := connect(t, NewProgramServer(p))
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{}
	for _, tool := range list.Tools {
		allowed[tool.Name] = true
		if !strings.Contains(plugin.Skill, "`"+tool.Name+"`") {
			t.Errorf("skill does not mention tool %q", tool.Name)
		}
	}
	if len(allowed) != 15 {
		t.Fatalf("got %d tools, want 15", len(allowed))
	}
	for _, tok := range []string{
		string(contract.OK), string(contract.Invalid), string(contract.Refused), string(contract.Canceled), string(contract.Uncertain),
		contract.RefreshCurrent, contract.RefreshUpdated, contract.RefreshConflicted, contract.RefreshResolving, contract.RefreshAborted,
		contract.StepComplete, contract.StepAbort,
		string(contract.LocalChanges), string(contract.RequirementsNotMet), string(contract.NotFound),
		string(contract.PullRequestClosed), string(contract.StaleRevision), string(contract.UnknownWorkspace),
		"base", "expected_tip", "snapshot", "paths", "state", "step", "keep", "hold", "head", "discard",
	} {
		allowed[tok] = true
	}
	ident := regexp.MustCompile("`([a-z][a-z0-9_]*)`")
	for _, m := range ident.FindAllStringSubmatch(plugin.Skill, -1) {
		if !allowed[m[1]] {
			t.Errorf("skill references unknown identifier %q", m[1])
		}
	}
}

func TestDefinitionsStaySmall(t *testing.T) {
	ctx, cs := connect(t, NewServer())
	readList, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	readRaw, err := json.Marshal(readList.Tools)
	if err != nil {
		t.Fatal(err)
	}
	inst := cs.InitializeResult().Instructions
	t.Logf("read-only tools=%d bytes=%d instructions=%d", len(readList.Tools), len(readRaw), len(inst))
	if len(readRaw) > 6500 {
		t.Errorf("read-only tools/list = %d bytes, want <= 6500", len(readRaw))
	}
	if len(inst) > 1000 {
		t.Errorf("instructions = %d bytes, want <= 1000", len(inst))
	}

	p, _ := testProgram(t, "exit 1")
	wctx, wcs := connect(t, NewProgramServer(p))
	fullList, err := wcs.ListTools(wctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	fullRaw, err := json.Marshal(fullList.Tools)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("workspace tools=%d bytes=%d", len(fullList.Tools), len(fullRaw))
	if len(fullRaw) > 13500 {
		t.Errorf("workspace tools/list = %d bytes, want <= 13500", len(fullRaw))
	}
}

func TestRefusedHints(t *testing.T) {
	want := []contract.Reason{
		contract.NotHolder, contract.Held, contract.StaleRevision, contract.Busy, contract.Unresolved,
		contract.UnknownWorkspace, contract.UnknownCursor, contract.PullRequestClosed, contract.LocalChanges,
	}
	if len(refusedHints) != len(want) {
		t.Fatalf("refusedHints has %d entries, want %d", len(refusedHints), len(want))
	}
	problems := []contract.ProblemEntry{{Field: "paths", Message: "check"}}
	for _, reason := range want {
		r := toolResult("", contract.Response{Outcome: contract.Refused, Reason: reason, Field: "handle", Problems: &problems})
		text := r.Content[0].(*mcp.TextContent).Text
		exp := "refused: " + string(reason) + " (handle). " + refusedHints[reason]
		if !r.IsError || text != exp || r.Meta[outcomeKey] != "refused" || r.Meta[reasonKey] != string(reason) || r.Meta[fieldKey] != "handle" || r.Meta[problemsKey] == nil {
			t.Errorf("%s: text=%q meta=%v (want %q)", reason, text, r.Meta, exp)
		}
	}
	for _, reason := range []contract.Reason{contract.NotFound, contract.BackendUnavailable, contract.RequirementsNotMet} {
		r := toolResult("", contract.Response{Outcome: contract.Refused, Reason: reason})
		if text := r.Content[0].(*mcp.TextContent).Text; text != "refused: "+string(reason) {
			t.Errorf("%s: text=%q, want plain refused reason", reason, text)
		}
	}
	for _, tc := range []struct {
		tool   string
		reason contract.Reason
		field  string
		hint   string
	}{
		{string(contract.OpResolve), contract.StaleRevision, "handle", "call refresh to check the merge state and retry"},
		{string(contract.OpRetire), contract.LocalChanges, "", "publish first, move named files outside the workspace, or call preview and pass its snapshot in discard to discard unfinished work"},
		{string(contract.OpPublish), contract.StaleRevision, "handle", refusedHints[contract.StaleRevision]},
		{string(contract.OpRefresh), contract.LocalChanges, "", refusedHints[contract.LocalChanges]},
		{string(contract.OpPublish), contract.PullRequestClosed, "handle", "if the workspace has unpublished changes, prepare a new workspace and copy them into it"},
		{string(contract.OpRefresh), contract.PullRequestClosed, "handle", "if the workspace has unpublished changes, prepare a new workspace and copy them into it"},
		{string(contract.OpHold), contract.PullRequestClosed, "handle", "if the workspace has unpublished changes, prepare a new workspace and copy them into it"},
		{string(contract.OpReleaseHold), contract.PullRequestClosed, "handle", "no further action is needed on this pull request"},
	} {
		r := toolResult(tc.tool, contract.Response{Outcome: contract.Refused, Reason: tc.reason, Field: tc.field})
		exp := "refused: " + string(tc.reason)
		if tc.field != "" {
			exp += " (" + tc.field + ")"
		}
		exp += ". " + tc.hint
		if text := r.Content[0].(*mcp.TextContent).Text; text != exp || r.Meta[outcomeKey] != "refused" || r.Meta[reasonKey] != string(tc.reason) {
			t.Errorf("%s/%s: text=%q meta=%v, want %q", tc.tool, tc.reason, text, r.Meta, exp)
		}
	}
}

func TestCompactReadArgs(t *testing.T) {
	ctx, cs := connect(t, NewServer())
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s %v: res=%+v err=%v", name, args, res, err)
		}
		out, ok := res.StructuredContent.(map[string]any)
		if !ok {
			raw, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	if got := call("lanes", map[string]any{"holder": "self", "compact": true}); len(got["lanes"].([]any)) != 0 {
		t.Errorf("lanes holder=self: %v", got["lanes"])
	}
	if got := call("lanes", map[string]any{"holder": "none", "compact": true}); len(got["lanes"].([]any)) != 1 {
		t.Errorf("lanes holder=none: %v", got["lanes"])
	}
	if got := call("ci_status", map[string]any{"pull_request": 1, "compact": true}); len(got["checks"].([]any)) != 0 {
		t.Errorf("ci_status compact=true: %v", got["checks"])
	}
	if got := call("ci_status", map[string]any{"pull_request": 1, "include_excerpts": false}); len(got["checks"].([]any)) != 1 {
		t.Errorf("ci_status include_excerpts=false: %v", got["checks"])
	}

	t.Run("backend program forwarding and projection", func(t *testing.T) {
		head := strings.Repeat("a", 40)
		base := strings.Repeat("b", 40)
		p, dir := testProgram(t, `cat > "$d/request"
case "$(cat "$d/request")" in
  *'"lanes"'*) echo '{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":["sample"],"lanes":[{"handle":"w1","repository":"sample","base":"`+base+`","created_at":"2026-01-01T00:00:00Z","holder":"none","unresolved":false,"path":"/tmp/example-lane"}]}}' ;;
  *'"ci_status"'*) echo '{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":1,"head":"`+head+`","checks":[{"name":"pass","conclusion":"success"},{"name":"skip","conclusion":"skipped"},{"name":"fail","conclusion":"failure","excerpt":"boom"}]}}' ;;
  *) exit 1 ;;
esac`)
		pctx, pcs := connect(t, NewProgramServer(p))
		pcall := func(name string, args map[string]any) (map[string]any, string) {
			t.Helper()
			res, err := pcs.CallTool(pctx, &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil || res.IsError {
				t.Fatalf("%s %v: res=%+v err=%v", name, args, res, err)
			}
			raw, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			var out map[string]any
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
			reqBytes, err := os.ReadFile(filepath.Join(dir, "request"))
			if err != nil {
				t.Fatal(err)
			}
			return out, string(reqBytes)
		}

		got, req := pcall("lanes", map[string]any{"repository": "sample", "holder": "none", "compact": true})
		lanes := got["lanes"].([]any)
		if !strings.Contains(req, `"holder":"none"`) || !strings.Contains(req, `"compact":true`) ||
			len(lanes) != 1 || lanes[0].(map[string]any)["path"] != nil {
			t.Errorf("lanes none+compact: req=%s got=%v", req, got)
		}
		got, req = pcall("lanes", map[string]any{"repository": "sample", "holder": "self", "compact": true})
		if !strings.Contains(req, `"holder":"self"`) || len(got["lanes"].([]any)) != 0 {
			t.Errorf("lanes self+compact: req=%s got=%v", req, got)
		}
		got, req = pcall("ci_status", map[string]any{"repository": "sample", "pull_request": 1, "compact": true})
		checks := got["checks"].([]any)
		if !strings.Contains(req, `"compact":true`) || len(checks) != 1 ||
			checks[0].(map[string]any)["name"] != "fail" || checks[0].(map[string]any)["excerpt"] != nil {
			t.Errorf("ci_status compact: req=%s got=%v", req, got)
		}
		got, req = pcall("ci_status", map[string]any{"repository": "sample", "pull_request": 1, "include_excerpts": false})
		checks = got["checks"].([]any)
		if !strings.Contains(req, `"include_excerpts":false`) || len(checks) != 3 ||
			checks[2].(map[string]any)["excerpt"] != nil {
			t.Errorf("ci_status include_excerpts=false: req=%s got=%v", req, got)
		}
	})
}
