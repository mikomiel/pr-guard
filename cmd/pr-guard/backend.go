package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/backend"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/secret"
)

func parseLimitFlag(raw, flag string, least, most int) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || strconv.Itoa(n) != raw || n < least || n > most {
		return 0, fmt.Errorf("%s must be a number from %d to %d", flag, least, most)
	}
	return n, nil
}

func joinedFlagError(arg string, flags ...string) error {
	for _, flag := range flags {
		if strings.HasPrefix(arg, flag+"=") {
			kind := "the number"
			switch flag {
			case "--backend", "--config":
				kind = "the path"
			case "--version":
				kind = "the version number"
			}
			return fmt.Errorf("write %s and %s as two arguments", flag, kind)
		}
	}
	return nil
}

func checkCleanupArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--config":
			if i+1 == len(args) {
				return errors.New("--config needs a path")
			}
			i++
		case "--unstarted-max-age-seconds":
			if i+1 == len(args) {
				return errors.New("--unstarted-max-age-seconds needs a number")
			}
			i++
		default:
			if err := joinedFlagError(args[i], "--config", "--unstarted-max-age-seconds"); err != nil {
				return err
			}
		}
	}
	return nil
}

// backendOption takes "--backend PATH" or "--config FILE" and optional
// concurrency limit flags out of a command that supports it. This is the only
// way to select a backend. It separates invalid options or paths (badBackend)
// from a configuration refusal on a regular file (badConfig).
func backendOption(ctx context.Context, args []string) ([]string, *adapter.Program, string, error, error) {
	if len(args) == 0 || !slices.Contains([]string{"mcp", "read", "doctor", "tools"}, args[0]) {
		return args, nil, "", nil, nil
	}
	rest, option, path := []string{args[0]}, "", ""
	var limits adapter.ProgramLimits
	var sawPrograms, sawWaits bool
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--version":
			rest = append(rest, args[i])
			if i+1 < len(args) {
				rest = append(rest, args[i+1])
				i++
			}
		case "--backend", "--config":
			if option != "" {
				return args, nil, "", errors.New("use only one --backend or --config"), nil
			}
			if i+1 == len(args) {
				return args, nil, "", errors.New(args[i] + " needs a path"), nil
			}
			option, path = args[i], args[i+1]
			i++
		case "--max-programs":
			if sawPrograms {
				return args, nil, "", errors.New("use --max-programs only once"), nil
			}
			if i+1 == len(args) {
				return args, nil, "", errors.New("--max-programs needs a number"), nil
			}
			n, err := parseLimitFlag(args[i+1], "--max-programs", 2, config.MaxProgramsLimit)
			if err != nil {
				return args, nil, "", err, nil
			}
			limits.MaxPrograms, sawPrograms = n, true
			i++
		case "--max-waits":
			if sawWaits {
				return args, nil, "", errors.New("use --max-waits only once"), nil
			}
			if i+1 == len(args) {
				return args, nil, "", errors.New("--max-waits needs a number"), nil
			}
			n, err := parseLimitFlag(args[i+1], "--max-waits", 1, config.MaxWaitsLimit)
			if err != nil {
				return args, nil, "", err, nil
			}
			limits.MaxWaits, sawWaits = n, true
			i++
		default:
			if err := joinedFlagError(args[i], "--backend", "--config", "--max-programs", "--max-waits"); err != nil {
				return args, nil, "", err, nil
			}
			rest = append(rest, args[i])
		}
	}
	if (sawPrograms || sawWaits) && option == "" {
		return args, nil, "", errors.New("--max-programs and --max-waits need --backend or --config"), nil
	}
	switch option {
	case "--backend":
		program, err := adapter.NewProgramWithLimits(ctx, path, limits)
		return rest, program, "", err, nil
	case "--config":
		if err := backend.CheckConfig(path); err != nil {
			return rest, nil, "", err, nil
		}
		program, err := adapter.NewBuiltInWithLimits(ctx, path, limits)
		if err == nil {
			return rest, program, path, nil, nil
		}
		if _, loadErr := config.Load(path); loadErr != nil {
			if limits.MaxPrograms != 0 && limits.MaxWaits != 0 && limits.MaxWaits >= limits.MaxPrograms {
				return rest, nil, "", errors.New("max_waits must be less than max_programs"), nil
			}
			return rest, nil, path, nil, loadErr
		}
		return rest, nil, path, err, nil
	}
	return args, nil, "", nil, nil
}

// runBackend answers one request as the built-in backend. The adapter starts it
// for --config.
func runBackend(args []string, in io.Reader, out, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "--config" || !filepath.IsAbs(args[1]) {
		msg := "backend needs --config FILE with an absolute path and nothing else"
		switch {
		case len(args) == 1 && args[0] == "--config":
			msg = "--config needs a path"
		case len(args) >= 1 && joinedFlagError(args[0], "--config") != nil:
			msg = joinedFlagError(args[0], "--config").Error()
		case len(args) > 2 && args[0] == "--config":
			msg = "unexpected argument"
		}
		fmt.Fprintln(stderr, "pr-guard: "+msg+helpHint)
		return 2
	}
	cfg, err := config.Load(args[1])
	if err != nil { // The request still gets its answer: refused.
		fmt.Fprintln(stderr, "pr-guard:", err)
	}
	// From here on, a signal cancels what runs, also a token command, which has
	// its own process group.
	watch := func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), stopSignals()...)
	}
	if err := backend.Serve(cfg, in, out, watch); err != nil {
		if errors.Is(err, context.Canceled) {
			return 130
		}
		fmt.Fprintln(stderr, "pr-guard:", err)
		return 4
	}
	return 0
}

// checkFile runs "config check". It reports whether the backend can use the
// file, which it reads in the same way, and whether a token that the file names
// can be read. It drops the tokens. It runs no check command.
func checkFile(ctx context.Context, args []string) (fileReport, error) {
	if len(args) != 4 || args[1] != "check" || args[2] != "--config" || !filepath.IsAbs(args[3]) {
		msg := "use config check --config FILE with an absolute path"
		switch {
		case len(args) == 3 && args[1] == "check" && args[2] == "--config":
			msg = "--config needs a path"
		case len(args) >= 3 && args[1] == "check" && joinedFlagError(args[2], "--config") != nil:
			msg = joinedFlagError(args[2], "--config").Error()
		case len(args) > 4 && args[1] == "check" && args[2] == "--config":
			msg = "unexpected argument"
		}
		return fileReport{Outcome: contract.Invalid}, errors.New(msg + helpHint)
	}
	cfg, err := config.Load(args[3])
	if err != nil {
		return fileReport{Outcome: contract.Refused}, err
	}
	if cfg.Forge == nil {
		return fileReport{Outcome: contract.OK}, nil
	}
	keys, sources := []string{"forge.token"}, []secret.Source{cfg.Forge.Token}
	if cfg.Forge.WriteToken != nil {
		keys, sources = append(keys, "forge.write_token"), append(sources, *cfg.Forge.WriteToken)
	}
	var values []string
	for i, source := range sources {
		value, err := secret.Read(ctx, source)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return fileReport{Outcome: contract.Canceled}, errors.New(string(contract.Canceled))
			}
			return fileReport{Outcome: contract.Refused}, fmt.Errorf("key %s: %w", keys[i], err)
		}
		values = append(values, value.Reveal())
	}
	if len(values) == 2 && values[0] == values[1] {
		return fileReport{Outcome: contract.Refused}, errors.New("keys forge.token and forge.write_token must not give the same token")
	}
	report := fileReport{Outcome: contract.OK}
	for _, r := range cfg.Repositories {
		choice := scanChoice{Alias: r.Alias}
		if r.SecretScan != "" {
			choice.SecretScan = &r.SecretScan
		}
		report.Repositories = append(report.Repositories, choice)
	}
	return report, nil
}

// fileReport is the output of "config check".
type fileReport struct {
	Outcome      contract.Outcome `json:"outcome"`
	Repositories []scanChoice     `json:"repositories,omitempty"` // Only with [forge].
}

type scanChoice struct {
	Alias      string  `json:"alias"`
	SecretScan *string `json:"secret_scan"` // null: no choice.
}

// serveProgram ends when the client disconnects or ctx is canceled, after the
// running programs have ended.
func serveProgram(ctx context.Context, program *adapter.Program) error {
	catchPipeSignal()
	program.Failures = os.Stderr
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
