//go:build !unix

// Package procgroup runs a command so that a stop also reaches its children.
package procgroup

import (
	"errors"
	"os/exec"
	"time"
)

// Run needs process groups, so it runs nothing here.
func Run(*exec.Cmd, time.Duration) error { return errors.ErrUnsupported }
