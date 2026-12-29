//go:build unix

// Package procgroup runs a command so that a stop also reaches its children.
package procgroup

import (
	"cmp"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"syscall"
	"time"
)

// Supported reports whether Run can run a command.
const Supported = true

type pipe struct {
	orig io.Writer
	r, w *os.File
	done chan error
}

func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	return ta == tb && ta.Comparable() && a == b
}

func cancelGroup(signal func(syscall.Signal) error, grace time.Duration, deadline *time.Time) error {
	if err := signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		*deadline = time.Now().Add(grace)
		return err
	}
	*deadline = time.Now().Add(grace)
	return nil
}

// Run runs a command of exec.CommandContext in its own session, without a
// terminal to ask on. When the context ends, the whole process group gets
// SIGTERM and, after grace, SIGKILL. What is left of the group gets SIGKILL
// also after a normal end. A child that left the group is not stopped. stopped
// says that the context ended while the command ran. cmd.Process stays nil if
// the command did not start.
func Run(cmd *exec.Cmd, grace time.Duration) (stopped bool, err error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// The kernel does not reuse a process ID while a group has that ID. Once the
	// group is empty, a wrong target would need a new group leader with the same
	// ID right after the exit. IDs are given out in order, so the whole range
	// would have to pass in that moment.
	signal := func(s syscall.Signal) error { return syscall.Kill(-cmd.Process.Pid, s) }
	var deadline time.Time // Of a requested stop.
	cmd.Cancel = func() error { return cancelGroup(signal, grace, &deadline) }
	cmd.WaitDelay = grace // A child can keep stdin open.

	origOut, origErr := cmd.Stdout, cmd.Stderr
	defer func() { cmd.Stdout, cmd.Stderr = origOut, origErr }()
	var pipes []*pipe
	closePipes := func() {
		for _, p := range pipes {
			p.w.Close()
			p.r.Close()
		}
	}
	wrap := func(w io.Writer) (*os.File, error) {
		if w == nil {
			return nil, nil
		}
		if f, ok := w.(*os.File); ok {
			return f, nil
		}
		r, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		pipes = append(pipes, &pipe{orig: w, r: r, w: pw, done: make(chan error, 1)})
		return pw, nil
	}
	outFile, err := wrap(origOut)
	if err != nil {
		closePipes()
		return false, err
	}
	if outFile != nil {
		cmd.Stdout = outFile
	}
	if sameWriter(origOut, origErr) {
		if outFile != nil {
			cmd.Stderr = outFile
		}
	} else {
		errFile, err := wrap(origErr)
		if err != nil {
			closePipes()
			return false, err
		}
		if errFile != nil {
			cmd.Stderr = errFile
		}
	}

	if err := cmd.Start(); err != nil {
		closePipes()
		return false, err
	}
	for _, p := range pipes {
		p.w.Close()
		go func(p *pipe) {
			_, err := io.Copy(p.orig, p.r)
			if err != nil {
				p.r.Close()
			}
			p.done <- err
		}(p)
	}
	err = cmd.Wait()
	// The main process can end at once while a child still cleans up.
	for time.Now().Before(deadline) && signal(0) == nil {
		time.Sleep(10 * time.Millisecond)
	}
	signal(syscall.SIGKILL)
	// Only a child that left the group can still hold the pipe open.
	drainDeadline := time.Now().Add(grace)
	for _, p := range pipes {
		p.r.SetReadDeadline(drainDeadline)
	}
	var copyErr error
	for _, p := range pipes {
		if cerr := <-p.done; cerr != nil {
			if errors.Is(cerr, os.ErrDeadlineExceeded) {
				cerr = exec.ErrWaitDelay
			}
			copyErr = cmp.Or(copyErr, cerr)
		}
		p.r.Close()
	}
	if copyErr != nil && !errors.Is(copyErr, exec.ErrWaitDelay) {
		return !deadline.IsZero(), copyErr
	}
	return !deadline.IsZero(), cmp.Or(err, copyErr)
}
