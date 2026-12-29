// Package plugin holds the skill that the server serves. Its directory is laid
// out as the root of a Claude Code plugin.
package plugin

import (
	_ "embed"
	"strings"
)

// SkillURI is the MCP resource URI that serves SKILL.md.
const SkillURI = "skill://pr-guard/SKILL.md"

//go:embed skills/pr-guard/SKILL.md
var file string

// Skill is the SKILL.md that explains how to work with pr-guard tools. Its lines
// end with LF, also when Git wrote CRLF before the build.
var Skill = unixLines(file)

func unixLines(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }
