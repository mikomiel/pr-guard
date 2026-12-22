package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
)

// backendOption takes "--backend PATH" out of a command that supports it. This
// is the only way to select a program.
func backendOption(ctx context.Context, args []string) ([]string, *adapter.Program, error) {
	i := slices.Index(args, "--backend")
	if i < 1 || !slices.Contains([]string{"mcp", "read", "doctor", "tools"}, args[0]) {
		return args, nil, nil
	}
	if i+1 == len(args) {
		return args, nil, errors.New("missing path")
	}
	program, err := adapter.NewProgram(ctx, args[i+1])
	return slices.Concat(args[:i], args[i+2:]), program, err
}

// serveProgram ends when the client disconnects or ctx is canceled, after the
// running programs have ended.
func serveProgram(ctx context.Context, program *adapter.Program) error {
	// A client that closes only our stdout must cause a write error here. By
	// default the signal ends the adapter and leaves the programs running.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	// The session must not end before the reads that ctx cancels.
	session, err := adapter.NewProgramServer(program).Connect(context.WithoutCancel(ctx), program.Transport(), nil)
	if err != nil {
		return err
	}
	end := sync.OnceFunc(func() { program.End(session) })
	context.AfterFunc(ctx, func() {
		end()
		// Close waits for the last replies, also if the client reads nothing.
		time.AfterFunc(time.Second, func() { os.Exit(0) })
		session.Close()
	})
	err = session.Wait()
	end()
	if ctx.Err() != nil {
		return nil // Asked to stop.
	}
	return err
}
