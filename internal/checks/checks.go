// Package checks decides the results of the checks of one commit. It reads
// nothing: the caller passes every entry of that commit.
package checks

import (
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

// Descriptions that Forgejo writes itself. They are the only sign of a canceled
// job, and of a skipped job on 15.0.
const (
	skippedText  = "Has been skipped"
	canceledText = "Has been cancelled"
)

// Decide returns the current check of each name, sorted by name, and the one
// conclusion of the required names. A required name without an entry is a
// pending check. A commit status names no run or attempt, so no check has one.
func Decide(entries []forge.Status, required []string) ([]contract.Check, string) {
	// The largest ID of a name is the newest, in any order of the entries.
	newest := map[string]forge.Status{}
	for _, entry := range entries {
		if old, found := newest[entry.Name]; !found || entry.ID > old.ID {
			newest[entry.Name] = entry
		}
	}
	current := map[string]string{}
	for name, entry := range newest {
		current[name] = conclude(entry)
	}
	for _, name := range required {
		if _, found := current[name]; !found {
			current[name] = contract.ConclusionPending
		}
	}
	list := []contract.Check{}
	for _, name := range slices.Sorted(maps.Keys(current)) {
		list = append(list, contract.Check{Name: shown(name), Conclusion: current[name]})
	}
	return list, summarize(current, required)
}

// shown is a name that the contract accepts. The contract refuses the whole
// reply for one name that is empty or holds the replacement rune.
func shown(name string) string {
	if name == "" {
		return "?"
	}
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError { // also a byte that is not UTF-8
			return '?'
		}
		return r
	}, name)
}

func conclude(entry forge.Status) string {
	// Before the state: 15.0 reports a skipped job as success.
	if entry.Description == skippedText {
		return contract.ConclusionSkipped
	}
	switch entry.State {
	case "success":
		return contract.ConclusionSuccess
	case "pending":
		return contract.ConclusionPending
	case "skipped":
		return contract.ConclusionSkipped
	case "canceled", "cancelled":
		return contract.ConclusionCanceled
	case "failure":
		if entry.Description == canceledText {
			return contract.ConclusionCanceled
		}
	}
	// error, warning, blocked, neutral, empty and unknown states are failure, not
	// pending: nothing says that they will change, so a wait might never end.
	return contract.ConclusionFailure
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
	return contract.ConclusionSuccess
}
