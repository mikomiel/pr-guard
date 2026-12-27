// Package checks decides the results of the checks of one commit. It reads
// nothing: the caller passes every entry of that commit.
package checks

import (
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

// Decide returns the current check of each name, sorted by name, and the one
// conclusion of the required names. A required name without an entry is a
// pending check. No check has a run, an attempt or an excerpt.
func Decide(entries []forge.Status, required []string) ([]contract.Check, string) {
	current := map[string]string{}
	for name, entry := range Newest(entries) {
		current[name] = entry.Conclusion
	}
	for _, name := range required {
		if _, found := current[name]; !found {
			current[name] = contract.ConclusionPending
		}
	}
	list := []contract.Check{}
	for _, name := range slices.Sorted(maps.Keys(current)) {
		list = append(list, contract.Check{Name: Shown(name), Conclusion: current[name]})
	}
	return list, summarize(current, required)
}

// Newest returns the entry of each name that counts: the one with the largest
// ID, in any order of the entries.
func Newest(entries []forge.Status) map[string]forge.Status {
	newest := map[string]forge.Status{}
	for _, entry := range entries {
		if old, found := newest[entry.Name]; !found || entry.ID > old.ID {
			newest[entry.Name] = entry
		}
	}
	return newest
}

// Shown is a name that the contract accepts. The contract refuses the whole
// reply for one name that is empty, too long, or holds unsafe runes.
func Shown(name string) string {
	const maxName = 500
	clean := strings.Map(func(r rune) rune {
		if r == utf8.RuneError { // also a byte that is not UTF-8
			return '?'
		}
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp,
			unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, name)
	if clean == "" {
		return "?"
	}
	if utf8.RuneCountInString(clean) > maxName {
		return string([]rune(clean)[:maxName])
	}
	return clean
}

// summarize takes the first of failure, canceled, skipped and pending that a
// required name has: a result that already rules out success wins over one that
// still runs. Success needs every required name to be success. Without a
// required name, nothing can pass.
func summarize(current map[string]string, required []string) string {
	if len(required) == 0 {
		return contract.ConclusionPending
	}
	for _, conclusion := range []string{contract.ConclusionFailure, contract.ConclusionCanceled,
		contract.ConclusionSkipped, contract.ConclusionPending} {
		if slices.ContainsFunc(required, func(name string) bool { return current[name] == conclusion }) {
			return conclusion
		}
	}
	// A value that no driver should return is not success.
	if slices.ContainsFunc(required, func(name string) bool { return current[name] != contract.ConclusionSuccess }) {
		return contract.ConclusionFailure
	}
	return contract.ConclusionSuccess
}
