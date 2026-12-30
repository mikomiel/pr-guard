package main

import (
	"cmp"
	"context"
	"crypto/tls"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mikomiel/pr-guard/internal/contract"
)

const (
	defaultCheckUpdateURL     = "https://api.github.com/repos/mikomiel/pr-guard/releases/latest"
	canonicalReleaseTagPrefix = "https://github.com/mikomiel/pr-guard/releases/tag/"
	checkUpdateTimeout        = 10 * time.Second
	maxCheckUpdateBytes       = 1 << 20
	maxVersionLen             = 64
	maxReleaseURLLen          = 512
	maxContainerFileBytes     = 4 << 10
)

var (
	semverPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
	// SemVer 2.0.0: a prerelease and build metadata can follow X.Y.Z.
	currentPattern        = regexp.MustCompile(`^(\d+\.\d+\.\d+)(-(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	errRedirectRefused    = errors.New("redirects are refused")
	containerCgroupTokens = []string{"/docker/", "/docker-", "/kubepods", "/containerd/", "/cri-containerd-", "/crio-", "/libpod-", "/lxc/", "/buildkit/"}
)

type checkUpdateOptions struct {
	CurrentVersion string
	EndpointURL    string
	HTTPClient     *http.Client
	ExecutablePath string
	FileExists     func(string) bool
	Getenv         func(string) string
	ReadFile       func(string) ([]byte, error)
	GOOS           string
	Stdout, Stderr io.Writer
}

type installEnv struct {
	goos       string
	fileExists func(string) bool
	getenv     func(string) string
	readFile   func(string) ([]byte, error)
}

func (e installEnv) withDefaults() installEnv {
	if e.goos == "" {
		e.goos = runtime.GOOS
	}
	if e.fileExists == nil {
		e.fileExists = pathExists
	}
	if e.getenv == nil {
		e.getenv = os.Getenv
	}
	if e.readFile == nil {
		e.readFile = readSmallFile
	}
	return e
}

func readSmallFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxContainerFileBytes))
}

func isContainerInstall(env installEnv) bool {
	if env.fileExists != nil && (env.fileExists("/.dockerenv") || env.fileExists("/run/.containerenv")) {
		return true
	}
	if env.getenv != nil && (strings.TrimSpace(env.getenv("KUBERNETES_SERVICE_HOST")) != "" || strings.TrimSpace(env.getenv("container")) != "") {
		return true
	}
	if env.goos != "linux" || env.readFile == nil {
		return false
	}
	data, err := env.readFile("/proc/1/cgroup")
	if err != nil {
		return false
	}
	if len(data) > maxContainerFileBytes {
		data = data[:maxContainerFileBytes]
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		cg := strings.ToLower(parts[2])
		for _, tok := range containerCgroupTokens {
			if strings.Contains(cg, tok) {
				return true
			}
		}
	}
	return false
}

type checkUpdateResult struct {
	Outcome         contract.Outcome `json:"outcome"`
	CurrentVersion  string           `json:"current_version"`
	LatestVersion   string           `json:"latest_version"`
	Status          string           `json:"status"`
	UpdateAvailable bool             `json:"update_available"`
	ReleaseURL      string           `json:"release_url"`
	InstallMethod   string           `json:"install_method"`
	UpdateCommand   string           `json:"update_command"`
}

func refuseRedirect(*http.Request, []*http.Request) error { return errRedirectRefused }

func defaultCheckUpdateClient() *http.Client {
	transport := &http.Transport{}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		tlsCfg := transport.TLSClientConfig.Clone()
		tlsCfg.MinVersion = max(tlsCfg.MinVersion, tls.VersionTLS12)
		transport.TLSClientConfig = tlsCfg
	}
	return &http.Client{Timeout: checkUpdateTimeout, Transport: transport, CheckRedirect: refuseRedirect}
}

func parseCheckUpdateArgs(args []string) (bool, error) {
	var text bool
	for _, arg := range args {
		switch {
		case arg == "--text" && !text:
			text = true
		case arg == "--text":
			return false, errors.New("use --text only once")
		case strings.HasPrefix(arg, "--text="):
			return false, errors.New("--text takes no value")
		default:
			return false, errors.New("unexpected argument")
		}
	}
	return text, nil
}

func validateCheckUpdateURL(raw string) (string, error) {
	endpoint := strings.TrimSpace(raw)
	if endpoint == "" {
		endpoint = defaultCheckUpdateURL
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(endpoint, "#") {
		return "", errors.New("endpoint URL must use HTTPS without query, fragment, or credentials")
	}
	return endpoint, nil
}

func validateReleaseURL(raw, latest string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", errors.New("release URL contains control characters")
	}
	trimmed, want := strings.TrimSpace(raw), canonicalReleaseTagPrefix+"v"+latest
	if trimmed == "" {
		return want, nil
	}
	if len(trimmed) > maxReleaseURLLen || strings.ContainsFunc(trimmed, unicode.IsSpace) {
		return "", errors.New("release URL is invalid")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(trimmed, "#") ||
		strings.Contains(u.Path, "..") || trimmed != want {
		return "", errors.New("release URL does not match canonical release tag")
	}
	return trimmed, nil
}

func parseSemverString(raw string) ([3]uint64, bool) {
	var out [3]uint64
	if !semverPattern.MatchString(raw) {
		return out, false
	}
	for i, part := range strings.SplitN(raw, ".", 3) {
		v, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return out, false
		}
		out[i] = v
	}
	return out, true
}

// fetchLatestRelease queries the HTTPS latest-release endpoint and validates
// the returned semver tag and canonical GitHub release URL.
func fetchLatestRelease(ctx context.Context, client *http.Client, endpoint, currentVersion string) (latest, releaseURL string, outcome contract.Outcome, problem string) {
	endpoint, err := validateCheckUpdateURL(endpoint)
	if err != nil {
		return "", "", contract.Refused, err.Error()
	}
	if client == nil {
		client = defaultCheckUpdateClient()
	} else {
		copied := *client
		if copied.Timeout == 0 {
			copied.Timeout = checkUpdateTimeout
		}
		if copied.CheckRedirect == nil {
			copied.CheckRedirect = refuseRedirect
		}
		client = &copied
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", contract.Refused, "failed to build update check request"
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "pr-guard/"+currentVersion)
	resp, err := client.Do(req)
	if err != nil {
		netErr, isNetErr := errors.AsType[net.Error](err)
		switch {
		case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
			return "", "", contract.Canceled, "update check canceled"
		case errors.Is(err, errRedirectRefused):
			return "", "", contract.Refused, "redirects are refused"
		case errors.Is(err, context.DeadlineExceeded), isNetErr && netErr.Timeout():
			return "", "", contract.Refused, "update check timed out"
		default:
			return "", "", contract.Refused, "update check request failed"
		}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", contract.Refused, fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCheckUpdateBytes+1))
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return "", "", contract.Canceled, "update check canceled"
		}
		return "", "", contract.Refused, "failed to read release response"
	}
	if len(body) > maxCheckUpdateBytes {
		return "", "", contract.Refused, "release response exceeds 1 MiB limit"
	}
	var release struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := jsonv2.Unmarshal(body, &release); err != nil {
		return "", "", contract.Refused, "invalid release JSON"
	}
	latest, hasV := strings.CutPrefix(release.TagName, "v")
	if _, ok := parseSemverString(latest); !hasV || !ok {
		return "", "", contract.Refused, "invalid release tag format"
	}
	releaseURL, err = validateReleaseURL(release.HTMLURL, latest)
	if err != nil {
		return "", "", contract.Refused, err.Error()
	}
	return latest, releaseURL, contract.OK, ""
}

// compareRelease compares the release X.Y.Z with the running version by the
// precedence of SemVer 2.0.0. It is false if one of them is not a version, such
// as "dev". A prerelease or pseudo-version comes before the release with the same
// numbers. Build metadata, such as "+dirty", does not count.
func compareRelease(release, current string) (int, bool) {
	rel, ok := parseSemverString(release)
	parts := currentPattern.FindStringSubmatch(strings.TrimPrefix(strings.TrimSpace(current), "v"))
	if !ok || parts == nil {
		return 0, false
	}
	cur, ok := parseSemverString(parts[1])
	if !ok {
		return 0, false
	}
	prerelease := 0
	if parts[2] != "" {
		prerelease = 1
	}
	return cmp.Or(cmp.Compare(rel[0], cur[0]), cmp.Compare(rel[1], cur[1]), cmp.Compare(rel[2], cur[2]), prerelease), true
}

func resolveCheckStatus(currentVersion, latestVersion string) (string, bool) {
	order, ok := compareRelease(latestVersion, currentVersion)
	switch {
	case !ok:
		return "dev_build", false
	case order > 0:
		return "update_available", true
	default:
		return "up_to_date", false
	}
}

func sanitizeVersion(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsControl(r) && b.Len() < maxVersionLen {
			b.WriteRune(r)
		}
	}
	if v := strings.TrimPrefix(strings.TrimSpace(b.String()), "v"); v != "" {
		return v
	}
	return "dev"
}

func pathExists(path string) bool { _, err := os.Stat(path); return err == nil }

// detectInstallMethod infers the install method from the executable path and
// container signals without writing to disk.
func detectInstallMethod(exe string, env installEnv, latest string) (string, string) {
	p := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(exe)), "\\", "/")
	switch {
	case strings.Contains(p, "/uv/tools/"), strings.Contains(p, "/uv-tools/"), strings.Contains(p, "/uv/data/tools/"):
		return "uv_tool", "uv tool upgrade mm-pr-guard"
	case (strings.Contains(p, "/archive-v0/") || strings.Contains(p, "/environments-v")) &&
		(strings.Contains(p, "/.cache/uv/") || strings.Contains(p, "/caches/uv/") ||
			strings.Contains(p, "/uv/cache/") || strings.Contains(p, "/uv-cache/")):
		return "uvx", "uvx --refresh mm-pr-guard version"
	case strings.Contains(p, "/pipx/venvs/"):
		return "pipx", "pipx upgrade mm-pr-guard"
	case strings.Contains(p, "/.claude/plugins/"):
		return "claude_plugin", "claude plugin marketplace update pr-guard && claude plugin update pr-guard@pr-guard"
	case strings.Contains(p, strings.Join([]string{"", "opt", "homebrew", ""}, "/")),
		strings.Contains(p, strings.Join([]string{"", "home", "linuxbrew", ""}, "/")),
		strings.Contains(p, "/cellar/"):
		return "homebrew", "brew upgrade pr-guard"
	case strings.Contains(p, "/nix/store/"):
		return "nix", "Upgrade through your Nix package manager configuration"
	case isContainerInstall(env):
		return "container", "Pull the new container image digest"
	default:
		return "standalone", "Run pr-guard update for a release archive on Linux or macOS, go install github.com/mikomiel/pr-guard/cmd/pr-guard@v" + latest + " for a Go build, or download from GitHub Releases"
	}
}

// runCheckUpdate implements the on-demand `pr-guard check-update [--text]` command.
// It is never called during MCP server startup or tool execution.
func runCheckUpdate(ctx context.Context, args []string, opts checkUpdateOptions) int {
	out, stderr := opts.Stdout, opts.Stderr
	if out == nil {
		out = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	fail := func(outcome contract.Outcome, problem string) int {
		if _, err := fmt.Fprintf(out, "{\"outcome\":%q}\n", outcome); err != nil {
			fmt.Fprintln(stderr, "pr-guard: output failed")
			return 4
		}
		fmt.Fprintln(stderr, "pr-guard:", problem)
		switch outcome {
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
	textOut, err := parseCheckUpdateArgs(args)
	if err != nil {
		return fail(contract.Invalid, err.Error()+helpHint)
	}
	current := sanitizeVersion(opts.CurrentVersion)
	latest, releaseURL, outcome, problem := fetchLatestRelease(ctx, opts.HTTPClient, opts.EndpointURL, current)
	if outcome != contract.OK {
		return fail(outcome, problem)
	}
	exe := opts.ExecutablePath
	if exe == "" {
		if resolved, exeErr := os.Executable(); exeErr == nil {
			if target, symErr := filepath.EvalSymlinks(resolved); symErr == nil {
				resolved = target
			}
			exe = resolved
		}
	}
	env := installEnv{goos: opts.GOOS, fileExists: opts.FileExists, getenv: opts.Getenv, readFile: opts.ReadFile}.withDefaults()
	method, upgrade := detectInstallMethod(exe, env, latest)
	status, available := resolveCheckStatus(current, latest)
	if !textOut {
		encoded, err := jsonv2.Marshal(checkUpdateResult{contract.OK, current, latest, status, available, releaseURL, method, upgrade}, jsonv2.Deterministic(true))
		if err != nil {
			return fail(contract.Refused, "failed to encode update check output")
		}
		if _, err := out.Write(append(encoded, '\n')); err != nil {
			fmt.Fprintln(stderr, "pr-guard: output failed")
			return 4
		}
		return 0
	}
	msg := fmt.Sprintf("up to date: %s (latest %s)\ninstall method: %s\n", current, latest, method)
	if status == "update_available" {
		msg = fmt.Sprintf("update available: %s -> %s\ninstall method: %s\nupgrade: %s\nrelease: %s\n", current, latest, method, upgrade, releaseURL)
	} else if status == "dev_build" {
		msg = fmt.Sprintf("dev build: %s (latest release %s)\ninstall method: %s\nrelease: %s\n", current, latest, method, releaseURL)
	}
	if _, err := io.WriteString(out, msg); err != nil {
		fmt.Fprintln(stderr, "pr-guard: output failed")
		return 4
	}
	return 0
}
