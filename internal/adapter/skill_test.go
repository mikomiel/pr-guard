//go:build unix

package adapter

import (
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
