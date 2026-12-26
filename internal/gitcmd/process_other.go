//go:build !unix

package gitcmd

import "os/exec"

const supported = false

func runGroup(*exec.Cmd) error { return ErrNotSupported }
