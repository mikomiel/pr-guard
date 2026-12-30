package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/plugin"
)

func TestSkillAndInstallSkill(t *testing.T) {
	run := func(args ...string) (int, string, string) {
		var out, diag bytes.Buffer
		return runCLI(t.Context(), args, strings.NewReader(""), &out, &diag, adapter.Example), out.String(), diag.String()
	}
	if code, out, diag := run("skill"); code != 0 || out != plugin.Skill || diag != "" {
		t.Fatalf("skill: code=%d diag=%q len=%d", code, diag, len(out))
	}
	if code, out, diag := run("skill", "synthetic-marker"); code != 2 || out != "{\"outcome\":\"invalid_request\"}\n" || !strings.Contains(diag, "unexpected argument") || strings.Contains(diag, "synthetic-marker") {
		t.Fatalf("skill extra: code=%d out=%q diag=%q", code, out, diag)
	}
	for target, wantRel := range map[string]string{
		"claude": ".claude/skills/pr-guard", "codex": ".codex/skills/pr-guard",
		"opencode": ".config/opencode/skills/pr-guard", "cursor": ".cursor/skills/pr-guard",
		"pi": ".pi/agent/skills/pr-guard",
	} {
		if filepath.ToSlash(skillTargetDirs[target]) != wantRel {
			t.Errorf("target %s dir = %q, want %q", target, skillTargetDirs[target], wantRel)
		}
		dir := filepath.Join(t.TempDir(), target)
		code, out, diag := run("install-skill", "--target", target, "--dir", dir)
		var res installSkillResult
		if code != 0 || diag != "" || json.Unmarshal([]byte(out), &res) != nil || res.Outcome != contract.OK || res.Target != target || res.Path != filepath.Join(dir, "SKILL.md") || res.Bytes != len(plugin.Skill) {
			t.Fatalf("%s: code=%d diag=%q out=%q res=%+v", target, code, diag, out, res)
		}
		if got, err := os.ReadFile(res.Path); err != nil || string(got) != plugin.Skill {
			t.Fatalf("%s: read err=%v", target, err)
		}
		if code, out, diag = run("install-skill", "--target", target, "--dir", dir); code != 3 || out != "{\"outcome\":\"refused\"}\n" || !strings.Contains(diag, "--force") {
			t.Fatalf("%s overwrite refused: code=%d out=%q diag=%q", target, code, out, diag)
		}
		_ = os.WriteFile(res.Path, []byte("old"), 0o644)
		if code, _, diag = run("install-skill", "--target", target, "--dir", dir, "--force"); code != 0 || diag != "" {
			t.Fatalf("%s force: code=%d diag=%q", target, code, diag)
		}
		if got, err := os.ReadFile(res.Path); err != nil || string(got) != plugin.Skill {
			t.Fatalf("%s force read err=%v", target, err)
		}
	}
	base := t.TempDir()
	realDir, symDir, symFileDir, keep := filepath.Join(base, "real"), filepath.Join(base, "sym"), filepath.Join(base, "symf"), filepath.Join(base, "keep.md")
	_ = os.Mkdir(realDir, 0o755)
	_ = os.Mkdir(symFileDir, 0o755)
	_ = os.WriteFile(keep, []byte("keep"), 0o644)
	_ = os.Symlink(realDir, symDir)
	_ = os.Symlink(keep, filepath.Join(symFileDir, "SKILL.md"))
	for _, dir := range []string{symDir, filepath.Join(symDir, "nested"), symFileDir} {
		if code, out, diag := run("install-skill", "--target", "claude", "--dir", dir, "--force"); code != 3 || out != "{\"outcome\":\"refused\"}\n" || !strings.Contains(diag, "symlink") {
			t.Errorf("symlink %s: code=%d out=%q diag=%q", dir, code, out, diag)
		}
	}
	if got, _ := os.ReadFile(keep); string(got) != "keep" {
		t.Fatalf("symlink target modified: %q", got)
	}
	for _, tc := range []struct {
		args     []string
		wantDiag string
	}{
		{[]string{}, "--target is required"},
		{[]string{"--target"}, "--target needs a name"},
		{[]string{"--target", "claude", "--target", "codex"}, "use --target only once"},
		{[]string{"--target", "synthetic-marker"}, "--target must be claude, codex, opencode, cursor or pi"},
		{[]string{"--target=synthetic-marker"}, "write --target and the name as two arguments"},
		{[]string{"--target", "claude", "--dir"}, "--dir needs a path"},
		{[]string{"--target", "claude", "--dir", base, "--dir", base}, "use --dir only once"},
		{[]string{"--target", "claude", "--dir=synthetic-marker"}, "write --dir and the path as two arguments"},
		{[]string{"--target", "claude", "--dir", "synthetic-marker"}, "--dir must be an absolute path"},
		{[]string{"--target", "claude", "--force=true"}, "--force takes no value"},
		{[]string{"--target", "claude", "synthetic-marker"}, "unexpected argument"},
	} {
		if code, out, diag := run(append([]string{"install-skill"}, tc.args...)...); code != 2 || out != "{\"outcome\":\"invalid_request\"}\n" || !strings.Contains(diag, tc.wantDiag) || strings.Contains(diag, "synthetic-marker") {
			t.Errorf("%v: code=%d out=%q diag=%q (want %q)", tc.args, code, out, diag, tc.wantDiag)
		}
	}
}
