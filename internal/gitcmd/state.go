package gitcmd

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

var inProgressStates = []string{
	"MERGE_HEAD",
	"CHERRY_PICK_HEAD",
	"REVERT_HEAD",
	"rebase-merge",
	"rebase-apply",
	"sequencer",
}

// InProgress reports whether gitDir contains a marker for an unfinished Git
// merge, rebase, cherry-pick, revert or sequencer operation. Any Lstat error
// other than fs.ErrNotExist is returned so callers fail closed.
func InProgress(gitDir string) (bool, error) {
	for _, name := range inProgressStates {
		_, err := os.Lstat(filepath.Join(gitDir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}
