// Package redact cleans a text from a server before it reaches a model.
package redact

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A longer text is not cleaned: a cut could leave a part of a secret that no
// rule knows any more.
const maxInput = 64 << 10

const (
	removed = "[removed]"
	tooLong = "[The text is too long to show.]"
	cut     = " [cut]"
)

// Complete sequences only: CSI, OSC, DCS and the other strings with an end, and
// escapes with intermediate bytes. A single escape character goes with the other
// control characters. No CSI ends in "[", so that it cannot break a marker.
var sequences = regexp.MustCompile(`(?:\x1b\[|\x{9b})[0-?]*[ -/]*[@-Z\\-~]|` +
	`(?:\x1b[\]PX^_]|[\x{90}\x{98}\x{9d}-\x{9f}])[^\x07\x1b\x{9c}]*(?:\x07|\x1b\\|\x{9c})|\x1b[ -/]+[0-~]`)

var rules = []struct {
	find    *regexp.Regexp
	replace string
}{
	// A block without an end goes to the end of the text.
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----(?s:.*?)(?:-----END [A-Z0-9 ]*-----|\z)`), removed},
	// Tokens of GitHub, GitLab, AWS, Google and Slack.
	{regexp.MustCompile(`ghs_[A-Za-z0-9._-]{36,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{20,}|` +
		`(?:AKIA|ASIA)[A-Z0-9]{16}|AIza[A-Za-z0-9_-]{35}|ya29\.[A-Za-z0-9_-]{20,}|xox[abeoprs]-[A-Za-z0-9-]{10,}`), removed},
	// Every scheme: the rest of the line, or up to the quote that opens the value.
	{regexp.MustCompile(`(?i)(authorization[\\"'\x60*]*[ \t]*[:=][ \t*]*)(?:` +
		`(")(?:\\.|[^"\\\n])+|(')(?:\\.|[^'\\\n])+|(\x60)[^\x60\n]+|[^\n"'\x60*][^\n]*)`), "${1}${2}${3}${4}" + removed},
	// Without the name of the header, a short word can be normal text.
	{regexp.MustCompile(`(?i)((?:bearer|basic)[ \t]+)[A-Za-z0-9._~+/=-]{16,}`), "${1}" + removed},
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\\?#\s"'<>]*@`), "${1}" + removed + "@"},
	{regexp.MustCompile(`(?i)([?&](?:access_token|private_token|token|api_?key|key|password|secret|sig|signature|` +
		`x-amz-credential|x-amz-signature|x-amz-security-token)=)[^&#\s"'<>]+`), "${1}" + removed},
	// A name in a Windows path can have spaces, if a separator follows it.
	{regexp.MustCompile(`(?i)([A-Za-z]:(?:\\+|/)Users(?:\\+|/))(?:[^\\/\n"':]+([\\/])|[^\\/\s"':]+)`), "${1}" + removed + "${2}"},
	{regexp.MustCompile(`(/home/|/Users/)[^/\\\s\x1b"':\[]+`), "${1}" + removed},
}

// Text removes control characters except newline and tab, terminal sequences and
// invisible characters, and the secrets: the given values, known formats,
// credentials in URLs and user names in home directory paths. A character that
// nobody sees must not hide a secret, and a sequence must not take a part of one.
// So the secrets go before and after the sequences. Shorten the result, never the
// input.
func Text(text string, secrets ...string) string {
	if len(text) > maxInput {
		text = tooLong
	}
	// The first pass keeps what a sequence is made of.
	text = hide(strip(strings.ToValidUTF8(text, ""), "\x1b\x07\u0090\u0098\u009b\u009c\u009d\u009e\u009f"), secrets)
	text = hide(strip(sequences.ReplaceAllString(text, ""), ""), secrets)
	// A very short value can be a part of the words that replace it.
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			return ""
		}
	}
	return text
}

func hide(text string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, removed)
		}
	}
	for _, rule := range rules {
		text = rule.find.ReplaceAllString(text, rule.replace)
	}
	return text
}

// strip removes control and invisible characters, but not those in keep.
func strip(text, keep string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && !strings.ContainsRune(keep, r) && unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp,
			unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, text)
}

// Shorten returns at most limit characters and marks a text that it cut. limit
// has room for the mark.
func Shorten(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit-len(cut)]) + cut
}
