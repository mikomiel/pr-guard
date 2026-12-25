//go:build !unix

package adapter

import (
	"errors"
	"os"
	"os/exec"
)

// NewProgram refuses every program here, so the functions below never run.
const programsSupported = false

func newGroup(*exec.Cmd)        {}
func stopGroup(*exec.Cmd) error { return errors.ErrUnsupported }
func killGroup(*exec.Cmd)       {}
func groupRuns(*exec.Cmd) bool  { return false }

func exitStatus(*os.ProcessState) string { return "" }
