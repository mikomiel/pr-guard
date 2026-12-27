// Package sandbox has helpers for tests. Production code does not import it.
package sandbox

import (
	"context"
	"os"
	"os/exec"
)

// Git builds a command that ignores the user's and the system's configuration.
func Git(ctx context.Context, dir string, args ...string) *exec.Cmd {
	// The repositories are disposable: do not wait for the disk, and start no
	// maintenance that still writes while the directory is removed.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsync=none", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	return cmd
}
