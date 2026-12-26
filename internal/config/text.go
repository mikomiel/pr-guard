package config

import (
	"errors"
	"slices"
	"time"
)

// parseText reads the key text of one repository, after its checks: the name of
// the command of [[checks]] that writes the texts of a publication. It returns
// what the command adds to the time of one write.
func parseText(entry map[string]any, where string, checks []Check, r *Repository) (time.Duration, error) {
	value, found := entry["text"]
	if !found {
		return 0, nil
	}
	name, _ := value.(string)
	at := slices.IndexFunc(checks, func(c Check) bool { return c.Name == name })
	// A check answers in another way, so one command cannot be both.
	if at < 0 || slices.Contains(r.Checks, name) {
		return 0, errors.New("key text" + where + " must be a name from [[checks]] that is not in checks of this entry")
	}
	r.Text = name
	// It runs before the commit, and again for the description of the new head.
	extra := 2 * checks[at].Limit
	// The scan also judges the second answer, once more than without the command.
	if scan := slices.IndexFunc(checks, func(c Check) bool { return c.Name == r.SecretScan }); scan >= 0 {
		extra += checks[scan].Limit
	}
	return extra, nil
}
