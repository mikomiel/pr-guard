package hook

import (
	"errors"
	"slices"

	"github.com/mikomiel/pr-guard/internal/config"
)

// ErrNoScanChoice says that the operator has made no choice about the secret
// scan of the repository. Nothing of it may be published then.
var ErrNoScanChoice = errors.New("the repository has no secret_scan")

var errScan = errors.New("the checks of the repository do not fit its configuration")

// Configured returns the checks of a repository in the order in which they run.
// none is true only if there is no check and the scan is off. all and repository
// come from one loaded Config.
func Configured(all []config.Check, repository config.Repository) (checks []Check, none bool, err error) {
	scan := repository.SecretScan
	if scan == "" {
		return nil, false, ErrNoScanChoice
	}
	if scan != config.SecretScanOff && !slices.Contains(repository.Checks, scan) {
		return nil, false, errScan // It would run nowhere.
	}
	for _, name := range repository.Checks {
		at := slices.IndexFunc(all, func(c config.Check) bool { return c.Name == name })
		if at < 0 {
			return nil, false, errScan
		}
		checks = append(checks, Check{Name: name, Stage: "check", Args: all[at].Command, Limit: all[at].Limit,
			Scan: name == scan})
	}
	return checks, len(checks) == 0, nil
}
