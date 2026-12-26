// Package redact cleans a text from a server before it reaches a model.
package redact

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A longer text is not cleaned: a cut could leave a part of a secret that no
// rule knows any more.
const maxInput = 64 << 10

// MaxLog is the limit of Log in bytes.
const MaxLog = 1 << 20

const (
	removed = "[removed]"
	tooLong = "[The text is too long to show.]"
	codes   = "[The text has terminal codes and is not shown.]"
	cut     = " [cut]"
)

// The codes of a colored log. They have no text of their own.
var colors = regexp.MustCompile(`(?:\x1b\[|\x{9b})[0-9;:]*[mK]`)

// What starts any other terminal code. Where such a code ends is not sure, so it
// could take or keep a part of a secret.
const starts = "\x1b\u0090\u0098\u009b\u009d\u009e\u009f"

// A rule removes too much rather than too little.
var rules = []struct {
	find    *regexp.Regexp
	replace string
}{
	// A block without an end goes to the end of the text.
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----(?s:.*?)(?:-----END [A-Z0-9 ]*-----|\z)`), removed},
	// Tokens of GitHub, GitLab, AWS, Google and Slack.
	{regexp.MustCompile(`ghs_[A-Za-z0-9._-]{36,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{20,}|` +
		`(?:AKIA|ASIA)[A-Z0-9]{16}|AIza[A-Za-z0-9_-]{35}|ya29\.[A-Za-z0-9_-]{20,}|xox[abeoprs]-[A-Za-z0-9-]{10,}`), removed},
	// Every scheme and every quoting: the rest of the line.
	{regexp.MustCompile(`(?i)(authorization[\\"'\x60*]*[ \t]*[:=])[^\n]+`), "${1} " + removed},
	// Without the name of the header, a short word can be normal text.
	{regexp.MustCompile(`(?i)((?:bearer|basic)[ \t]+)[A-Za-z0-9._~+/=-]{16,}`), "${1}" + removed},
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\\?#\s"'<>]*@`), "${1}" + removed + "@"},
	// Also "client_secret" and "X-Amz-Signature", and ";" as the end of "&amp;".
	{regexp.MustCompile(`(?i)([?&#;](?:[a-z0-9_.-]*(?:token|password|secret|signature|credential|api[_-]?key)|key|sig)=)[^&#\s"'<>]+`),
		"${1}" + removed},
	// A name in a Windows path can have spaces, so it goes on to the next separator.
	{regexp.MustCompile(`(?i)([A-Z]:(?:\\+|/)Users(?:\\+|/))[^\\/\n":]+`), "${1}" + removed},
	{regexp.MustCompile(`(/home/|/Users/)[^/\\\s":\[]+`), "${1}" + removed},
}

// Text removes control characters except newline and tab, color codes and
// invisible characters, and then the secrets: the given values, known formats,
// credentials in URLs and user names in home directory paths. A character that
// nobody sees must not hide a secret, so it goes first. A text with another
// terminal code is not shown. Shorten the result, never the input.
func Text(text string, secrets ...string) string {
	return clean(text, maxInput, secrets)
}

// Log is Text for a whole log. Cut the result with Tail, never the input.
func Log(text string, secrets ...string) string {
	return clean(text, MaxLog, secrets)
}

func clean(text string, limit int, secrets []string) string {
	if len(text) > limit {
		text = tooLong
	}
	text = colors.ReplaceAllString(strings.ToValidUTF8(text, ""), "")
	if strings.ContainsAny(text, starts) {
		text = codes
	}
	text = hide(strip(text), secrets)
	// A very short value can be a part of the words that replace it.
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			return ""
		}
	}
	return text
}

func hide(text string, secrets []string) string {
	// The longest goes first: another one can be a part of it.
	secrets = slices.SortedFunc(slices.Values(secrets), func(a, b string) int { return len(b) - len(a) })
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

// strip removes control and invisible characters.
func strip(text string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp,
			unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, text)
}

// Tail returns the end of text, at most limit characters, and marks a text that
// it cut. limit has room for the mark.
func Tail(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return strings.TrimPrefix(cut, " ") + " " + string(runes[len(runes)-(limit-len(cut)):])
}

// Shorten returns at most limit characters and marks a text that it cut. limit
// has room for the mark.
func Shorten(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit-len(cut)]) + cut
}
