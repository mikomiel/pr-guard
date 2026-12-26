package publish

import (
	"bytes"
	"strings"
)

// markers is what a text has of conflicts, each with its count. A conflict is the
// text from a line that starts with seven "<", over a line of seven "=", to a line
// that starts with seven ">". After seven "<", "|" or ">" comes a space or the end
// of the line. Indented lines do not count, and neither does a binary file.
type markers struct {
	conflicts map[string]int
	lines     map[string]int // Also a marker without the rest of its conflict.
}

func findMarkers(content []byte) markers {
	m := markers{map[string]int{}, map[string]int{}}
	if bytes.IndexByte(content, 0) >= 0 {
		return m
	}
	starts := func(line, mark string) bool {
		rest, ok := strings.CutPrefix(line, strings.Repeat(mark, 7))
		return ok && (rest == "" || rest[0] == ' ')
	}
	var text strings.Builder // The conflict that is open.
	open, middle := false, false
	for line := range strings.Lines(string(content)) {
		line = strings.TrimRight(line, "\r\n")
		first, last := starts(line, "<"), starts(line, ">")
		if first {
			text.Reset()
			open, middle = true, false
		}
		if open {
			text.WriteString(line + "\n")
		}
		switch {
		case line == "=======":
			middle = open
		case last && middle:
			m.conflicts[text.String()]++
			open, middle = false, false
		}
		if first || last || line == "=======" || starts(line, "|") {
			m.lines[line]++
		}
	}
	return m
}

// more reports if a has something more often than b.
func more(a, b map[string]int) bool {
	for text, n := range a {
		if n > b[text] {
			return true
		}
	}
	return false
}
