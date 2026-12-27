package publish

import (
	"bytes"
	"strings"
)

// markers is what a text has of conflicts. A conflict is the text from a line that
// starts with seven "<", over a line of seven "=", to a line that starts with seven
// ">". After seven "<", "|" or ">" comes a space or the end of the line. Indented
// lines do not count, and neither does a binary file.
type markers struct {
	conflicts map[string]bool
	loose     map[string]int // Marker lines that are in no whole conflict, counted.
	// For a file that a merge has written, spare is how many lines of seven "=" a
	// resolution can keep: all but one for each line of seven "<". A line right
	// after a conflict counts twice, because Git writes it once if both sides of
	// the conflict end with it.
	spare int
}

func findMarkers(content []byte) markers {
	m := markers{map[string]bool{}, map[string]int{}, 0}
	if bytes.IndexByte(content, 0) >= 0 {
		return m
	}
	starts := func(line, mark string) bool {
		rest, ok := strings.CutPrefix(line, strings.Repeat(mark, 7))
		return ok && (rest == "" || rest[0] == ' ')
	}
	// The conflict that is open: its text and its marker lines.
	var text strings.Builder
	var lines []string
	open, middle := false, false
	closed := false   // The line before ends a conflict.
	flush := func() { // It never ended, so its lines are loose.
		for _, line := range lines {
			m.loose[line]++
		}
		lines = nil
	}
	for line := range strings.Lines(string(content)) {
		line = strings.TrimRight(line, "\r\n")
		first, last := starts(line, "<"), starts(line, ">")
		if first {
			m.spare--
			flush()
			text.Reset()
			open, middle = true, false
		}
		if open {
			text.WriteString(line + "\n")
		}
		if first || last || line == "=======" || starts(line, "|") {
			lines = append(lines, line)
		}
		switch {
		case line == "=======":
			m.spare++
			if closed {
				m.spare++
			}
			middle = open
		case last && middle:
			m.conflicts[text.String()] = true
			lines = nil
			open, middle = false, false
		}
		closed = last
		if !open {
			flush()
		}
	}
	flush()
	return m
}
