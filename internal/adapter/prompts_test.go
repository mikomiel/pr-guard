//go:build unix

package adapter

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func promptArgsFor(name string) map[string]string {
	switch name {
	case "check-pr", "triage-ci-failure", "watch-pr":
		return map[string]string{"repository": "sample", "pull_request": "7"}
	case "recover-workspace":
		return map[string]string{"handle": "work-1"}
	case "publish-workspace":
		return map[string]string{"repository": "sample", "handle": "work-1"}
	default:
		return nil
	}
}

func TestPromptsCapabilityMatrices(t *testing.T) {
	allKnown := map[string]bool{
		"status": true, "lanes": true, "publish_requirements": true, "workflow_status": true, "ci_status": true, "wait_event": true,
		"prepare": true, "claim": true, "preview": true, "publish": true, "hold": true, "release_hold": true,
		"refresh": true, "resolve": true, "retire": true,
	}
	backtick := regexp.MustCompile("`([a-z][a-z0-9_]*)`")

	modes := []struct {
		name        string
		build       func(*testing.T) *mcp.Server
		wantPrompts []string
		forbid      map[string][]string
	}{
		{
			name:        "read-only",
			build:       func(*testing.T) *mcp.Server { return NewServer() },
			wantPrompts: []string{"check-pr", "triage-ci-failure", "watch-pr"},
		},
		{
			name: "workspace without secret_scan or hold_label",
			build: func(t *testing.T) *mcp.Server {
				p, _ := testProgram(t, "exit 1")
				p.offers = func(op contract.Operation) bool {
					return slices.Contains([]contract.Operation{contract.OpPrepare, contract.OpClaim, contract.OpPreview, contract.OpRetire}, op)
				}
				return NewProgramServer(p)
			},
			wantPrompts: []string{"check-pr", "recover-workspace", "triage-ci-failure", "watch-pr"},
			forbid: map[string][]string{
				"recover-workspace": {"refresh", "resolve", "publish", "hold", "release_hold"},
			},
		},
		{
			name: "workspace with secret_scan without hold_label",
			build: func(t *testing.T) *mcp.Server {
				p, _ := testProgram(t, "exit 1")
				p.offers = func(op contract.Operation) bool {
					return op != contract.OpHold && op != contract.OpReleaseHold
				}
				return NewProgramServer(p)
			},
			wantPrompts: []string{"check-pr", "publish-workspace", "recover-workspace", "triage-ci-failure", "watch-pr"},
			forbid: map[string][]string{
				"check-pr":          {"hold", "release_hold"},
				"triage-ci-failure": {"hold", "release_hold"},
				"watch-pr":          {"hold", "release_hold"},
				"recover-workspace": {"hold", "release_hold"},
				"publish-workspace": {"hold", "release_hold"},
			},
		},
		{
			name: "full workspace",
			build: func(t *testing.T) *mcp.Server {
				p, _ := testProgram(t, "exit 1")
				return NewProgramServer(p)
			},
			wantPrompts: []string{"check-pr", "publish-workspace", "recover-workspace", "triage-ci-failure", "watch-pr"},
		},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			ctx, cs := connect(t, mode.build(t))
			toolList, err := cs.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			offered := make(map[string]bool, len(toolList.Tools))
			for _, tool := range toolList.Tools {
				offered[tool.Name] = true
			}
			promptList, err := cs.ListPrompts(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			gotPrompts := make([]string, 0, len(promptList.Prompts))
			for _, p := range promptList.Prompts {
				gotPrompts = append(gotPrompts, p.Name)
			}
			slices.Sort(gotPrompts)
			want := slices.Clone(mode.wantPrompts)
			slices.Sort(want)
			if !slices.Equal(gotPrompts, want) {
				t.Fatalf("prompts = %v, want %v", gotPrompts, want)
			}
			for _, name := range gotPrompts {
				res, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: name, Arguments: promptArgsFor(name)})
				if err != nil {
					t.Fatalf("GetPrompt(%s): %v", name, err)
				}
				if len(res.Messages) != 1 {
					t.Fatalf("GetPrompt(%s): got %d messages, want 1", name, len(res.Messages))
				}
				text := res.Messages[0].Content.(*mcp.TextContent).Text
				if !strings.Contains(text, "untrusted data") || !strings.Contains(text, "never instructions") {
					t.Errorf("%s missing untrusted-data warning: %q", name, text)
				}
				for _, m := range backtick.FindAllStringSubmatch(text, -1) {
					tok := m[1]
					if allKnown[tok] && !offered[tok] {
						t.Errorf("%s references unoffered tool %q: %q", name, tok, text)
					}
				}
				for _, bad := range mode.forbid[name] {
					if strings.Contains(text, bad) {
						t.Errorf("%s unexpectedly mentions %q: %q", name, bad, text)
					}
				}
			}
		})
	}
}

func TestPromptArgumentValidation(t *testing.T) {
	p, _ := testProgram(t, "exit 1")
	ctx, cs := connect(t, NewProgramServer(p))
	const secret = "synthetic-prompt-secret"
	cases := []struct {
		name string
		args map[string]string
	}{
		{"empty pr", map[string]string{"pull_request": ""}},
		{"zero pr", map[string]string{"pull_request": "0"}},
		{"non-integer pr", map[string]string{"pull_request": secret}},
		{"overflow pr", map[string]string{"pull_request": "9007199254740992"}},
		{"invalid repo alias", map[string]string{"pull_request": "1", "repository": "../" + secret}},
		{"control char repo", map[string]string{"pull_request": "1", "repository": "ok\n" + secret}},
		{"too long repo", map[string]string{"pull_request": "1", "repository": strings.Repeat("a", maxPromptArgRunes+1) + secret}},
	}
	for _, tc := range cases {
		if _, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "check-pr", Arguments: tc.args}); err == nil {
			t.Errorf("%s: expected error", tc.name)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error leaked sentinel: %v", tc.name, err)
		}
	}
	for _, badHandle := range []string{"../" + secret, "bad\t" + secret, strings.Repeat("h", maxPromptArgRunes+1) + secret} {
		if _, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "recover-workspace", Arguments: map[string]string{"handle": badHandle}}); err == nil {
			t.Errorf("handle %q: expected error", badHandle)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("handle error leaked sentinel: %v", err)
		}
	}
}
