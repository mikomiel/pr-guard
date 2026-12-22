// Command pr-guard serves pull request reads over MCP stdio or the command line.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxInput = 64 << 10

func main() {
	if len(os.Args) == 2 && os.Args[1] == "mcp" {
		if err := adapter.NewServer().Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			fmt.Fprintln(os.Stderr, "MCP session failed")
			os.Exit(1)
		}
		return
	}
	// A backend program has its own process group, so a signal must not end the
	// adapter before that program has stopped. A second signal does.
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // nohup ignores it.
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	context.AfterFunc(ctx, stop)
	if args, program, err := backendOption(ctx, os.Args[1:]); err == nil && program != nil && len(args) == 1 && args[0] == "mcp" {
		if err := serveProgram(ctx, program); err != nil {
			fmt.Fprintln(os.Stderr, "MCP session failed")
			os.Exit(1)
		}
		return
	}
	code := runCLI(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, adapter.Example)
	stop()
	os.Exit(code)
}

func runCLI(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer, backend contract.Backend) int {
	args, program, badBackend := backendOption(ctx, args)
	server := adapter.NewServer
	if program != nil {
		backend = program.Read
		server = func() *mcp.Server { return adapter.NewProgramServer(program) }
	}
	if wantsHelp(args) {
		if _, err := io.WriteString(out, usage); err != nil {
			fmt.Fprintln(stderr, "pr-guard: output failed")
			return 4
		}
		return 0
	}
	var result any
	var problem string
	res := contract.Response{Outcome: contract.Invalid}
	switch {
	case badBackend != nil:
		problem = "--backend needs the absolute path of a regular file" + helpHint
	case len(args) == 1 && args[0] == "version":
		result = map[string]any{"name": "pr-guard", "version": "dev", "contract_version": contract.Version}
		res.Outcome = contract.OK
	case len(args) == 1 && args[0] == "doctor":
		if program != nil {
			program.Stderr = stderr
		}
		d := doctor(ctx, server(), backend, program != nil)
		res, result = d.Response, d
	case len(args) == 1 && args[0] == "tools":
		c, err := inspect(ctx, server())
		res.Outcome = inspectOutcome(ctx, err)
		result = map[string]contract.Outcome{"outcome": res.Outcome}
		if err == nil {
			result = map[string]any{"contract_version": contract.Version, "tools": c.tools}
		}
	case len(args) >= 2 && args[0] == "read":
		version := 1
		if args[1] == "--version" {
			if len(args) != 4 {
				break
			}
			n, err := strconv.Atoi(args[2])
			if err != nil || strconv.Itoa(n) != args[2] {
				result = map[string]any{"outcome": contract.Invalid, "reason": contract.UnsupportedVersion}
				break
			}
			version = n
		} else if len(args) != 2 {
			break
		}
		op := contract.Operation(args[len(args)-1])
		if !knownRead(op) {
			problem = "unknown operation" + helpHint
		}
		res = readCLI(ctx, in, backend, version, op)
		result = res
	case len(args) == 0:
		problem = "missing command" + helpHint
	case !slices.Contains([]string{"help", "--help", "-h", "version", "doctor", "tools", "read", "mcp"}, args[0]):
		// Do not echo the argument. It can hold a mistyped secret.
		problem = "unknown command" + helpHint
	}
	if result == nil {
		// A malformed command has no parsed request version to report.
		result = map[string]contract.Outcome{"outcome": contract.Invalid}
	}
	if len(args) > 0 && args[0] == "mcp" {
		out = io.Discard // The client expects only the protocol there.
	}
	if err := json.NewEncoder(out).Encode(result); err != nil {
		fmt.Fprintln(stderr, "pr-guard: output failed")
		return 4
	}
	if res.Outcome == contract.OK {
		return 0
	}
	if problem == "" {
		problem = string(res.Outcome)
	}
	fmt.Fprintln(stderr, "pr-guard:", problem)
	switch res.Outcome {
	case contract.Invalid:
		return 2
	case contract.Refused:
		return 3
	case contract.Canceled:
		return 130
	default:
		return 4
	}
}

func readCLI(ctx context.Context, in io.Reader, backend contract.Backend, version int, op contract.Operation) contract.Response {
	res := contract.Response{Version: version, Outcome: contract.Invalid, Reason: contract.UnsupportedVersion}
	if version != contract.Version {
		return res
	}
	if !knownRead(op) {
		res.Reason = contract.UnknownOperation
		return res
	}
	res.Reason = contract.ArgumentsTooLarge
	// The one-shot command must also respond to Ctrl+C while stdin is open.
	var raw []byte
	var err error
	ready := make(chan struct{})
	go func() {
		raw, err = io.ReadAll(io.LimitReader(in, maxInput+1))
		close(ready)
	}()
	select {
	case <-ctx.Done():
		res.Outcome, res.Reason = contract.Canceled, ""
	case <-ready:
		if err != nil {
			res.Outcome, res.Reason = contract.Uncertain, ""
		} else if len(raw) <= maxInput {
			return contract.Read(ctx, backend, version, op, raw)
		}
	}
	return res
}
