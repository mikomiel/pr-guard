//go:build unix

package adapter

import (
	"encoding/json"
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
}
