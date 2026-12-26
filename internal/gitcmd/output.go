package gitcmd

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/mikomiel/pr-guard/internal/procgroup"
)

// run runs cmd with stdin and copies its stdout to out. exec could copy both,
// but then it fails a command that ended well if a copy still runs WaitDelay
// after the end. So Wait must not wait for a copy here. A child in the group is
// killed when cmd ends; what it did not write by then is lost without an error.
func run(ctx context.Context, cmd *exec.Cmd, stdin []byte, out io.Writer) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	defer w.Close()
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	cmd.Stdout = w
	var ended atomic.Bool
	read := make(chan error, 1)
	go func() { read <- drain(ctx, r, out, &ended) }()
	// Git need not read all. Wait closes the pipe, and so does a failed start.
	go func() {
		in.Write(stdin)
		in.Close()
	}()
	_, err = procgroup.Run(cmd, stopGrace)
	w.Close()
	ended.Store(true)
	r.SetReadDeadline(time.Now().Add(stopGrace)) // For a read that waits now.
	return cmp.Or(err, <-read)
}

// drain copies r to out until all writers have closed it. When ended is set, the
// group of the command is killed, so only a child that left it can still write.
// The reads then wait for it for stopGrace in total, and it never gets more time
// than ctx. A slow out costs none of that wait.
func drain(ctx context.Context, r *os.File, out io.Writer, ended *atomic.Bool) error {
	buf := make([]byte, 32<<10)
	left := stopGrace
	for {
		after, start := ended.Load(), time.Now()
		if after {
			if err := ctx.Err(); err != nil {
				return err
			}
			r.SetReadDeadline(start.Add(left))
		}
		n, err := r.Read(buf)
		if after {
			left -= time.Since(start)
		}
		out.Write(buf[:n])
		switch {
		case err == io.EOF:
			return nil
		case errors.Is(err, os.ErrDeadlineExceeded):
			return exec.ErrWaitDelay
		case err != nil:
			return err
		}
	}
}
