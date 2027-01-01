package main

import (
	"path/filepath"
	"strings"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
)

type configInitResult struct {
	Outcome contract.Outcome `json:"outcome"`
	Path    string           `json:"path"`
	Forge   string           `json:"forge"`
	Alias   string           `json:"alias"`
}

// runConfigInit handles "pr-guard config init" with strict two-argument flags
// and value-free diagnostics.
func runConfigInit(args []string) (any, contract.Outcome, string) {
	var outPath string
	var opts config.InitOptions
	seen := make(map[string]bool)
	targets := map[string]*string{
		"--out":           &outPath,
		"--forge":         &opts.ForgeKind,
		"--url":           &opts.ForgeURL,
		"--alias":         &opts.Alias,
		"--repo":          &opts.Repository,
		"--token-file":    &opts.TokenFile,
		"--state-dir":     &opts.StateDir,
		"--workspace-dir": &opts.WorkspaceDir,
		"--principal":     &opts.Principal,
	}
	for i := 0; i < len(args); i++ {
		flag := args[i]
		if name, _, joined := strings.Cut(flag, "="); joined {
			if _, ok := targets[name]; ok {
				return nil, contract.Invalid, "write " + name + " and its value as two arguments" + helpHint
			}
			return nil, contract.Invalid, "unknown flag" + helpHint
		}
		dst, ok := targets[flag]
		if !ok {
			if strings.HasPrefix(flag, "-") {
				return nil, contract.Invalid, "unknown flag" + helpHint
			}
			return nil, contract.Invalid, "unexpected argument" + helpHint
		}
		if seen[flag] {
			return nil, contract.Invalid, "use " + flag + " only once" + helpHint
		}
		if i+1 == len(args) {
			return nil, contract.Invalid, flag + " needs a value" + helpHint
		}
		seen[flag] = true
		*dst = args[i+1]
		i++
	}
	for _, req := range []string{"--out", "--forge", "--alias", "--repo"} {
		if !seen[req] || *targets[req] == "" {
			return nil, contract.Invalid, req + " is required" + helpHint
		}
	}
	if (opts.ForgeKind == "forgejo" || opts.ForgeKind == "gitlab") && (!seen["--url"] || opts.ForgeURL == "") {
		return nil, contract.Invalid, "--url is required for " + opts.ForgeKind + helpHint
	}
	if !filepath.IsAbs(outPath) {
		return nil, contract.Invalid, "--out must be an absolute path" + helpHint
	}
	if err := config.WriteStarter(outPath, opts); err != nil {
		return map[string]contract.Outcome{"outcome": contract.Refused}, contract.Refused, err.Error()
	}
	return configInitResult{
		Outcome: contract.OK,
		Path:    filepath.Clean(outPath),
		Forge:   opts.ForgeKind,
		Alias:   opts.Alias,
	}, contract.OK, ""
}
