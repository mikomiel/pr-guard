package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// SecretScanOff as secret_scan says that the operator wants no scan.
const SecretScanOff = "off"

// MaxCheckName is in characters. A refusal holds the name.
const MaxCheckName = 100

// The times of one write.
const (
	// The adapter stops a write after AdapterWriteLimit.
	AdapterWriteLimit = 10 * time.Minute
	// WriteLimit is the budget of the built-in backend for one write. It ends
	// first, so that the backend itself answers.
	WriteLimit = AdapterWriteLimit - 30*time.Second
	PushLimit  = 5 * time.Minute
	ReadLimit  = 30 * time.Second // Of one read of the remote branch.
	// For tokens, fetch, commit, pull request and the stop of each check.
	writeMargin = 30 * time.Second
	// The checks and the text command of one publication get the rest, 3m. They
	// must leave the time of the push and of one read before and after it.
	checksLimit = WriteLimit - PushLimit - 2*ReadLimit - writeMargin
	// Commit checks run once per publication: in Judge before moving HEAD (reused
	// by Push on the identical commit) or once in Push on a retry. parseScan adds
	// the runs on the texts.
	checkRuns = 1
)

const defaultCheckTime = 30 * time.Second

const maxStartSeconds = 7 * 24 * 60 * 60

// parseWaiting reads the keys of one repository that only next_step uses.
func parseWaiting(entry map[string]any, where string, r *Repository) error {
	if value, found := entry["waiting_checks"]; found {
		names, ok := texts(value)
		if !ok || !isCheckList(names) {
			return errors.New("key waiting_checks" + where + " must be a list of 1 to 50 different check names without space at the start or end")
		}
		r.WaitingChecks = names
	}
	if value, found := entry["start_limit_seconds"]; found {
		seconds, ok := value.(int64)
		if !ok || seconds < 1 || seconds > maxStartSeconds {
			return fmt.Errorf("key start_limit_seconds%s must be a number from 1 to %d", where, maxStartSeconds)
		}
		r.StartLimit = time.Duration(seconds) * time.Second
	}
	return nil
}

// Check is one entry of [[checks]].
type Check struct {
	Name    string
	Command []string // The absolute path of the program first.
	Limit   time.Duration
}

func parseChecks(value any) ([]Check, error) {
	notList := errors.New("key checks must be a list of [[checks]] tables")
	list, ok := value.([]any)
	if !ok {
		return nil, notList
	}
	var checks []Check
	for i, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, notList
		}
		where := fmt.Sprintf(" in entry %d of checks", i+1)
		if err := knownKeys(entry, where, "name", "command", "timeout_seconds"); err != nil {
			return nil, err
		}
		for _, key := range []string{"name", "command"} {
			if entry[key] == nil {
				return nil, errors.New("key " + key + " is missing" + where)
			}
		}
		name, ok := entry["name"].(string)
		switch {
		case !ok || !isCheckList([]string{name}) || name == SecretScanOff || utf8.RuneCountInString(name) > MaxCheckName ||
			strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }):
			return nil, fmt.Errorf(`key name%s must be a check name of 1 to %d printable characters, without space at the start or end, and not "off"`, where, MaxCheckName)
		case slices.ContainsFunc(checks, func(c Check) bool { return c.Name == name }):
			return nil, errors.New("key name" + where + " repeats an earlier name")
		}
		args, ok := texts(entry["command"])
		if !ok || !isCommand(args) {
			return nil, errors.New("key command" + where + " must be a list of arguments that starts with the absolute path of a program")
		}
		check := Check{Name: name, Command: args, Limit: defaultCheckTime}
		if value, found := entry["timeout_seconds"]; found {
			most := int64(checksLimit / checkRuns / time.Second)
			seconds, ok := value.(int64)
			if !ok || seconds < 1 || seconds > most {
				return nil, fmt.Errorf("key timeout_seconds%s must be a number from 1 to %d", where, most)
			}
			check.Limit = time.Duration(seconds) * time.Second
		}
		checks = append(checks, check)
	}
	return checks, nil
}

// parseScan reads the keys checks, secret_scan and text of one repository, after its
// required_checks: a client sees the names of both as requirements.
func parseScan(entry map[string]any, where string, checks []Check, r *Repository) error {
	if value, found := entry["checks"]; found {
		invalid := errors.New("key checks" + where + " must be a list of different names from [[checks]]")
		names, ok := texts(value)
		if !ok {
			return invalid
		}
		for i, name := range names {
			known := slices.ContainsFunc(checks, func(c Check) bool { return c.Name == name })
			if !known || slices.Contains(names[:i], name) {
				return invalid
			}
			if slices.Contains(r.RequiredChecks, name) {
				return errors.New("key checks" + where + " and required_checks must not have the same name")
			}
		}
		r.Checks = names
	}
	if value, found := entry["secret_scan"]; found {
		name, ok := value.(string)
		if !ok || name != SecretScanOff && !slices.Contains(r.Checks, name) {
			return errors.New("key secret_scan" + where + ` must be "off" or one of the names in checks of this entry`)
		}
		r.SecretScan = name
	}
	// The scan also judges the text of a publication, before all of that.
	total, err := parseText(entry, where, checks, r)
	if err != nil {
		return err
	}
	for _, c := range checks {
		if slices.Contains(r.Checks, c.Name) {
			total += checkRuns * c.Limit
			if c.Name == r.SecretScan {
				total += c.Limit
			}
		}
	}
	if total > checksLimit && r.Text != "" {
		return fmt.Errorf("key text%s: one publication can run text twice, each check once and secret_scan three times; "+
			"counted so, the time limits add up to more than %d seconds", where, int(checksLimit/time.Second))
	}
	if total > checksLimit {
		return fmt.Errorf("key checks%s: one publication can run each check once and secret_scan twice; "+
			"counted so, the time limits add up to more than %d seconds", where, int(checksLimit/time.Second))
	}
	return nil
}

// isCommand reports whether args can be started without a shell.
func isCommand(args []string) bool {
	return len(args) > 0 && filepath.IsAbs(args[0]) &&
		!slices.ContainsFunc(args, func(s string) bool { return strings.ContainsRune(s, 0) })
}
