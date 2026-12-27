package workspace

import (
	"io"
	"os/exec"
	"time"

	"github.com/mikomiel/pr-guard/internal/procgroup"
)

// Without cgo only lsof of the system lists the files of other processes.
const lsofMost = 64 << 20 // Bytes of output.

// Tests replace this.
var lsofPath = "/usr/sbin/lsof"

// programs runs lsof, which shows the processes of this user, or all for root.
func (l *look) programs() (int, error) {
	cmd := exec.CommandContext(l.ctx, lsofPath, "-n", "-P", "-w", "-F", "pfDin")
	cmd.Env, cmd.Dir = []string{}, "/"
	output := &capped{left: lsofMost}
	cmd.Stdout, cmd.Stderr = output, io.Discard
	stopped, err := procgroup.Run(cmd, time.Second)
	if stopped || err != nil || output.left < 0 {
		return 0, errUseUnknown
	}
	return l.lsofPrograms(output.kept.Bytes(), cmd.Process.Pid)
}
