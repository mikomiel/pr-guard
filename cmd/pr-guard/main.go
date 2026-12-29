// Command pr-guard serves pull request reads over MCP stdio or the command line.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/plugin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxInput = 64 << 10

func main() {
	// Before the signal handling below, so that SIGTERM ends a backend process
	// that still waits for its request.
	if len(os.Args) > 1 && os.Args[1] == "backend" && !wantsHelp(os.Args[1:]) {
		os.Exit(runBackend(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// Also before it: "run" passes signals on to its program.
	if len(os.Args) > 1 && os.Args[1] == "run" && !wantsHelp(os.Args[1:]) {
		os.Exit(runLocked(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) == 2 && os.Args[1] == "mcp" {
		if err := adapter.NewServer().Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			fmt.Fprintln(os.Stderr, "MCP session failed")
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
	context.AfterFunc(ctx, stop) // A second signal ends the adapter at once.
	if args, program, _, err, badConfig := backendOption(ctx, os.Args[1:]); err == nil && badConfig == nil && program != nil && len(args) == 1 && args[0] == "mcp" {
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
	args, program, configPath, badBackend, badConfig := backendOption(ctx, args)
	server := adapter.NewServer
	if program != nil {
		program.Failures = stderr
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
		problem = badBackend.Error() + helpHint
	case badConfig != nil && len(args) == 1 && (args[0] == "mcp" || args[0] == "tools"):
		res.Outcome = contract.Refused
		result, problem = map[string]contract.Outcome{"outcome": contract.Refused}, badConfig.Error()
	case badConfig != nil && len(args) >= 1 && args[0] == "doctor":
		probe, pErr := parseDoctorProbe(args)
		if pErr != "" {
			problem = pErr
			break
		}
		c, _ := inspect(ctx, adapter.NewServer())
		checks := map[string]contract.Outcome{"mcp_server": contract.Refused, "backend_read": contract.Refused}
		if probe {
			checks["forge_probe"] = contract.Refused
		}
		d := diagnosis{
			Response: contract.Response{Version: contract.Version, Outcome: contract.Refused, Reason: contract.BackendUnavailable},
			Build:    c.build, Go: runtime.Version(), Contract: contract.Version, Protocols: c.protocols,
			Backend: "program",
			Checks:  checks,
		}
		res, result, problem = d.Response, d, badConfig.Error()
	case len(args) == 1 && (args[0] == "version" || args[0] == "--version"):
		result = map[string]any{"name": "pr-guard", "version": adapter.BuildVersion(), "contract_version": contract.Version}
		res.Outcome = contract.OK
	case len(args) > 0 && args[0] == "skill":
		if len(args) != 1 {
			problem = "unexpected argument" + helpHint
			break
		}
		if _, err := io.WriteString(out, plugin.Skill); err != nil {
			fmt.Fprintln(stderr, "pr-guard: output failed")
			return 4
		}
		return 0
	case len(args) > 0 && args[0] == "install-skill":
		result, res.Outcome, problem = installSkill(args[1:])
	case len(args) > 0 && args[0] == "check-update":
		return runCheckUpdate(ctx, args[1:], checkUpdateOptions{CurrentVersion: adapter.BuildVersion(), Stdout: out, Stderr: stderr})
	case len(args) > 0 && args[0] == "update":
		return runUpdate(ctx, args[1:], updateOptions{CurrentVersion: adapter.BuildVersion(), Stdout: out, Stderr: stderr})
	case len(args) >= 1 && args[0] == "doctor":
		probe, pErr := parseDoctorProbe(args)
		if pErr != "" {
			problem = pErr
			break
		}
		if probe && configPath == "" {
			problem = "--probe requires --config FILE" + helpHint
			break
		}
		if program != nil {
			program.Stderr = stderr
		}
		var d diagnosis
		if probe {
			d = doctorWithProbe(ctx, server(), backend, configPath)
		} else {
			d = doctor(ctx, server(), backend, program != nil)
		}
		res, result = d.Response, d
	case len(args) == 1 && args[0] == "tools":
		c, err := inspect(ctx, server())
		res.Outcome = inspectOutcome(ctx, err)
		result = map[string]contract.Outcome{"outcome": res.Outcome}
		if err == nil {
			result = map[string]any{"contract_version": contract.Version, "tools": c.tools}
		}
	case len(args) > 0 && args[0] == "read":
		if len(args) == 1 {
			problem = "missing operation" + helpHint
			break
		}
		if err := joinedFlagError(args[1], "--version"); err != nil {
			problem = err.Error() + helpHint
			break
		}
		version := 1
		if args[1] == "--version" {
			if len(args) == 2 {
				problem = "--version needs a number" + helpHint
				break
			}
			if len(args) == 3 {
				if n, err := strconv.Atoi(args[2]); err == nil && strconv.Itoa(n) == args[2] {
					problem = "missing operation" + helpHint
				} else {
					problem = "--version needs a number" + helpHint
				}
				break
			}
			if len(args) > 4 {
				problem = "unexpected argument" + helpHint
				break
			}
			n, err := strconv.Atoi(args[2])
			if err != nil || strconv.Itoa(n) != args[2] {
				result = map[string]any{"outcome": contract.Invalid, "reason": contract.UnsupportedVersion}
				problem = "--version must be an integer"
				break
			}
			version = n
		} else if len(args) != 2 {
			problem = "unexpected argument" + helpHint
			break
		}
		op := contract.Operation(args[len(args)-1])
		if version == contract.Version && !knownRead(op) {
			problem = "unknown operation" + helpHint
		}
		if badConfig != nil {
			backend = func(context.Context, contract.Request) contract.Response {
				return contract.Response{Version: contract.Version, Outcome: contract.Refused, Reason: contract.BackendUnavailable}
			}
		}
		res = readCLI(ctx, in, backend, version, op)
		result = res
	case len(args) > 0 && args[0] == "config":
		if len(args) >= 2 && args[1] == "init" {
			result, res.Outcome, problem = runConfigInit(args[2:])
			break
		}
		report, err := checkFile(ctx, args)
		if err != nil {
			problem = err.Error()
		}
		res.Outcome, result = report.Outcome, report
	case len(args) > 0 && args[0] == "cleanup":
		if err := checkCleanupArgs(args[1:]); err != nil {
			problem = err.Error() + helpHint
			break
		}
		var err error
		result, res.Outcome, err = cleanWorkspaces(ctx, args)
		if err != nil {
			problem = err.Error()
		}
	case len(args) == 0:
		problem = "missing command" + helpHint
	case strings.HasPrefix(args[0], "--version="):
		problem = "--version takes no value" + helpHint
	case slices.Contains([]string{"help", "--help", "-h", "version", "--version", "doctor", "tools", "mcp"}, args[0]):
		problem = "unexpected argument" + helpHint
	default:
		// Do not echo the argument. It can hold a mistyped secret.
		problem = "unknown command" + helpHint
	}
	if result == nil {
		// A malformed command has no parsed request version to report.
		result = map[string]contract.Outcome{"outcome": contract.Invalid}
		if problem == "" {
			problem = string(contract.Invalid) + helpHint
		}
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
