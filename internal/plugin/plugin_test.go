package plugin

import (
	"strings"
	"testing"
)

func TestTheSkillIsTheSameFromACheckoutOnWindows(t *testing.T) {
	if got := unixLines(strings.ReplaceAll(Skill, "\n", "\r\n")); got != Skill || strings.Contains(got, "\r") {
		t.Errorf("the text begins with %q, want %q", got[:40], Skill[:40])
	}
}

// A skill file can carry executable markers or extra frontmatter keys in some
// clients. Keep SKILL.md strictly declarative and compact.
func TestTheSkillRunsNoCommand(t *testing.T) {
	head, body, ok := strings.Cut(strings.TrimPrefix(Skill, "---\n"), "\n---\n")
	if !strings.HasPrefix(Skill, "---\n") || !ok || strings.Contains(Skill, "\r") {
		t.Fatal("the skill has to begin with a head between two lines of ---, with plain line ends")
	}
	if lines := strings.Count(Skill, "\n"); lines > 120 {
		t.Errorf("skill has %d lines, want <= 120", lines)
	}
	for line := range strings.SplitSeq(head, "\n") {
		if !strings.HasPrefix(line, "name: ") && !strings.HasPrefix(line, "description: ") {
			t.Errorf("the head may hold only name and description, got %q", line)
		}
	}
	for _, mark := range []string{"!`", "```!"} {
		if strings.Contains(head, mark) || strings.Contains(body, mark) {
			t.Errorf("the skill holds %q, which a client can run as a command", mark)
		}
	}
}
