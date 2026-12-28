//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// runLocked runs "run": a program of the operator in the directory of a
// workspace, under the lock of the workspace. stdout belongs to the program. The
// streams are files, so a process that the program leaves behind does not delay
// the exit.
func runLocked(args []string, in, out, stderr *os.File) int {
	fail := func(code int, problem any) int {
		fmt.Fprintln(stderr, "pr-guard:", problem)
		return code
	}
	if len(args) < 4 || args[0] != "--config" || !filepath.IsAbs(args[1]) || !filepath.IsAbs(args[3]) {
		return fail(2, "use run --config FILE HANDLE PROGRAM [ARG...] with absolute paths for FILE and PROGRAM"+helpHint)
	}
	cfg, err := config.Load(args[1])
	if err != nil {
		return fail(3, err)
	}
	if cfg.StateDir == "" || !cfg.HasWorkspaceDir() || cfg.Principal == "" {
		return fail(3, "run needs the keys state_dir, workspace_dir and principal")
	}
	lock, dir, err := workspace.OccupyIn(cfg.StateDir, workspace.Roots{Default: cfg.WorkspaceDir, Repos: cfg.WorkspaceDirs()}, cfg.Principal, args[2])
	switch {
	case errors.Is(err, store.ErrBusy):
		return fail(3, "the workspace is busy: a write to it runs, or a program still uses its files")
	case err != nil:
		return fail(3, err)
	}
	// This process keeps the lock too, so a program that closes the file that it
	// got stays protected while this process lives.
	defer lock.Close()
	cmd := exec.Command(args[3], args[4:]...)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, in, out, stderr
	cmd.ExtraFiles = []*os.File{lock.File()}
	// Not procgroup: it takes the terminal away and ends what is left of the
	// group, which must keep the lock here.
	signals := make(chan os.Signal, 8)
	for _, s := range append(stopSignals(), syscall.SIGQUIT) {
		// Notify would end the ignore, for this process and for the program.
		if !signal.Ignored(s) {
			signal.Notify(signals, s)
		}
	}
	defer signal.Stop(signals)
	if cmd.Start() != nil { // The text of the error has the path.
		return fail(3, "cannot start the program")
	}
	go func() {
		for s := range signals {
			// A terminal sends Ctrl+C and Ctrl+\ to the program itself.
			if s == syscall.SIGTERM || s == syscall.SIGHUP {
				cmd.Process.Signal(s)
			}
		}
	}()
	cmd.Wait() // The state below says how the program ended.
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal()) // As a shell reports it.
	}
	return cmd.ProcessState.ExitCode()
}
