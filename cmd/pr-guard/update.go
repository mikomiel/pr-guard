package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

const (
	defaultDownloadBase = "https://github.com/mikomiel/pr-guard/releases/download"
	sumsTimeout         = 15 * time.Second
	archiveTimeout      = 120 * time.Second
	maxSumsBytes        = 64 << 10
	maxArchiveBytes     = 64 << 20
	maxBinaryBytes      = 100 << 20
	maxVersionOutBytes  = 4 << 10
)

var defaultDownloadHosts = []string{"github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"}

type updateOptions struct {
	CurrentVersion       string
	EndpointURL          string
	DownloadBaseURL      string
	AllowedDownloadHosts []string
	HTTPClient           *http.Client
	ExecutablePath       string
	FileExists           func(string) bool
	Getenv               func(string) string
	ReadFile             func(string) ([]byte, error)
	GOOS, GOARCH         string
	VerifyAttestation    func(ctx context.Context, archivePath, targetVersion string) error
	VerifyBinary         func(ctx context.Context, stagedPath, targetVersion string) error
	Stdout, Stderr       io.Writer
}

type updateResult struct {
	Outcome         contract.Outcome `json:"outcome"`
	Status          string           `json:"status,omitempty"`
	CurrentVersion  string           `json:"current_version,omitempty"`
	PreviousVersion string           `json:"previous_version,omitempty"`
	TargetVersion   string           `json:"target_version,omitempty"`
	InstallMethod   string           `json:"install_method,omitempty"`
	UpdateCommand   string           `json:"update_command,omitempty"`
	Executable      string           `json:"executable,omitempty"`
}

func parseUpdateArgs(args []string) (checkOnly bool, version string, err error) {
	var sawCheck, sawVersion bool
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--check":
			if sawCheck {
				return false, "", errors.New("use --check only once")
			}
			checkOnly, sawCheck = true, true
		case "--version":
			if sawVersion {
				return false, "", errors.New("use --version only once")
			}
			if i+1 == len(args) {
				return false, "", errors.New("--version needs a semver value")
			}
			if _, ok := parseSemverString(args[i+1]); !ok {
				return false, "", errors.New("--version must be X.Y.Z")
			}
			version, sawVersion, i = args[i+1], true, i+1
		default:
			if strings.HasPrefix(args[i], "--check=") {
				return false, "", errors.New("--check takes no value")
			}
			if strings.HasPrefix(args[i], "--version=") {
				return false, "", errors.New("write --version and X.Y.Z as two arguments")
			}
			return false, "", errors.New("unexpected argument")
		}
	}
	return checkOnly, version, nil
}

func downloadClient(base *http.Client, timeout time.Duration, extraHosts []string) *http.Client {
	allowed := slices.Clone(defaultDownloadHosts)
	for _, h := range extraHosts {
		allowed = append(allowed, strings.ToLower(strings.TrimSpace(h)))
	}
	var c http.Client
	if base != nil {
		c = *base
	} else {
		c = *defaultCheckUpdateClient()
	}
	c.Timeout = timeout
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 2 || req.URL.Scheme != "https" || req.URL.User != nil ||
			!slices.Contains(allowed, strings.ToLower(req.URL.Hostname())) {
			return errRedirectRefused
		}
		req.Header.Del("Authorization")
		return nil
	}
	return &c
}

func downloadTo(ctx context.Context, client *http.Client, rawURL string, dst io.Writer, maxBytes int64) (contract.Outcome, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return contract.Refused, "failed to build download request"
	}
	resp, err := client.Do(req)
	if err != nil {
		netErr, isNetErr := errors.AsType[net.Error](err)
		switch {
		case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
			return contract.Canceled, "update canceled"
		case errors.Is(err, errRedirectRefused):
			return contract.Refused, "download redirect refused"
		case errors.Is(err, context.DeadlineExceeded), isNetErr && netErr.Timeout():
			return contract.Refused, "download timed out"
		default:
			return contract.Refused, "download request failed"
		}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return contract.Refused, fmt.Sprintf("download returned HTTP status %d", resp.StatusCode)
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return contract.Canceled, "update canceled"
		}
		return contract.Refused, "failed to read download body"
	}
	if n > maxBytes {
		return contract.Refused, "download exceeds size limit"
	}
	return contract.OK, ""
}

func parseSHA256Sums(raw []byte, filename string) ([]byte, error) {
	var found []byte
	for line := range strings.SplitSeq(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if len(line) < 67 || (line[64:66] != "  " && line[64:66] != " *") {
			continue
		}
		if line[66:] != filename {
			continue
		}
		if found != nil {
			return nil, errors.New("duplicate checksum entry")
		}
		sum, err := hex.DecodeString(line[:64])
		if err != nil || len(sum) != sha256.Size {
			return nil, errors.New("invalid checksum format")
		}
		found = sum
	}
	if found == nil {
		return nil, errors.New("missing checksum entry")
	}
	return found, nil
}

func defaultVerifyAttestation(ctx context.Context, archivePath, targetVersion string) error {
	gh, err := exec.LookPath("gh")
	if err != nil {
		return errors.New("gh CLI (>= 2.68.0) is required to verify release provenance attestation")
	}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(vctx, gh, "attestation", "verify", archivePath,
		"--repo", "mikomiel/pr-guard",
		"--signer-workflow", "mikomiel/pr-guard/.github/workflows/release.yml",
		"--source-ref", "refs/tags/v"+targetVersion)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		if errors.Is(vctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		return errors.New("release provenance attestation verification failed")
	}
	return nil
}

func unsafeArchivePath(name string) bool {
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) || (len(name) >= 2 && name[1] == ':') {
		return true
	}
	return slices.Contains(strings.Split(strings.ReplaceAll(name, `\`, "/"), "/"), "..")
}

func stageBinary(archivePath, member string, root *os.Root, perm os.FileMode) (string, error) {
	af, err := os.Open(archivePath)
	if err != nil {
		return "", errors.New("cannot open downloaded archive")
	}
	defer af.Close()
	gz, err := gzip.NewReader(af)
	if err != nil {
		return "", errors.New("invalid release archive gzip")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var tmpName string
	keep := false
	defer func() {
		if !keep && tmpName != "" {
			_ = root.Remove(tmpName)
		}
	}()
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", errors.New("invalid release archive tar")
		}
		if unsafeArchivePath(hdr.Name) {
			return "", errors.New("unsafe path in release archive")
		}
		if hdr.Name != member {
			continue
		}
		if tmpName != "" {
			return "", errors.New("duplicate binary entry in release archive")
		}
		if hdr.Typeflag != tar.TypeReg {
			return "", errors.New("release archive binary entry is not a regular file")
		}
		if hdr.Size <= 0 || hdr.Size > maxBinaryBytes {
			return "", errors.New("release archive binary size is out of bounds")
		}
		candidate := ".pr-guard-update-" + strings.ToLower(rand.Text()) + ".tmp"
		f, err := root.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
		if err != nil {
			return "", errors.New("cannot create staged binary")
		}
		tmpName = candidate
		n, copyErr := io.Copy(f, io.LimitReader(tr, maxBinaryBytes+1))
		closeErr := errors.Join(f.Chmod((perm&0o755)|0o700), f.Sync(), f.Close())
		if copyErr != nil || closeErr != nil || n != hdr.Size {
			return "", errors.New("failed to stage release binary")
		}
	}
	if tmpName == "" {
		return "", errors.New("release archive is missing pr-guard binary")
	}
	keep = true
	return tmpName, nil
}

type boundedBuf struct {
	bytes.Buffer
	overflow bool
}

func (b *boundedBuf) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxVersionOutBytes {
		b.overflow = true
		return 0, errors.New("output exceeds limit")
	}
	return b.Buffer.Write(p)
}

func defaultVerifyBinary(ctx context.Context, stagedPath, targetVersion string) error {
	vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var buf boundedBuf
	cmd := exec.CommandContext(vctx, stagedPath, "version")
	cmd.Stdout, cmd.Stderr = &buf, io.Discard
	if err := cmd.Run(); err != nil || buf.overflow {
		if errors.Is(vctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		return errors.New("staged binary self-check failed")
	}
	var got struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := jsonv2.Unmarshal(buf.Bytes(), &got); err != nil || got.Name != "pr-guard" || got.Version != targetVersion {
		return errors.New("staged binary reported unexpected version")
	}
	return nil
}

// runUpdate implements the on-demand attested `pr-guard update [--check] [--version X.Y.Z]` command.
// It is never called during MCP server startup or tool execution.
func runUpdate(ctx context.Context, args []string, opts updateOptions) int {
	out, stderr := opts.Stdout, opts.Stderr
	if out == nil {
		out = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	emit := func(res updateResult, problem string) int {
		encoded, err := jsonv2.Marshal(res, jsonv2.Deterministic(true))
		if err != nil {
			fmt.Fprintln(stderr, "pr-guard: output failed")
			return 4
		}
		if _, err := out.Write(append(encoded, '\n')); err != nil {
			fmt.Fprintln(stderr, "pr-guard: output failed")
			return 4
		}
		if res.Outcome == contract.OK {
			return 0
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
	fail := func(outcome contract.Outcome, problem string) int {
		return emit(updateResult{Outcome: outcome}, problem)
	}
	checkOnly, target, err := parseUpdateArgs(args)
	if err != nil {
		return fail(contract.Invalid, err.Error()+helpHint)
	}
	exe := opts.ExecutablePath
	if exe == "" {
		if resolved, exeErr := os.Executable(); exeErr == nil {
			if resolved, symErr := filepath.EvalSymlinks(resolved); symErr == nil {
				exe = resolved
			}
		}
	}
	goos, goarch := opts.GOOS, opts.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	env := installEnv{goos: goos, fileExists: opts.FileExists, getenv: opts.Getenv, readFile: opts.ReadFile}.withDefaults()
	// Gate 1: refuse non-standalone installs before any network or disk access.
	if method, upgrade := detectInstallMethod(exe, env, target); method != "standalone" {
		return emit(updateResult{Outcome: contract.Refused, InstallMethod: method, UpdateCommand: upgrade},
			fmt.Sprintf("managed by %s; run: %s", method, upgrade))
	}
	// Gate 2: allow only Linux/macOS amd64/arm64 self-updates.
	if (goos != "linux" && goos != "darwin") || (goarch != "amd64" && goarch != "arm64") {
		return fail(contract.Refused, "unsupported platform for self-update")
	}
	// Gate 3: resolve target version and refuse downgrades.
	current := sanitizeVersion(opts.CurrentVersion)
	if target == "" {
		var outcome contract.Outcome
		var problem string
		target, _, outcome, problem = fetchLatestRelease(ctx, opts.HTTPClient, opts.EndpointURL, current)
		if outcome != contract.OK {
			return fail(outcome, problem)
		}
	}
	if cur, curOK := parseSemverString(strings.TrimPrefix(current, "v")); curOK {
		tgt, _ := parseSemverString(target)
		switch cmp := compareSemver(tgt, cur); {
		case cmp < 0:
			return fail(contract.Refused, "refusing to downgrade; install older releases manually")
		case cmp == 0:
			return emit(updateResult{Outcome: contract.OK, Status: "up_to_date", CurrentVersion: current, TargetVersion: target, InstallMethod: "standalone"}, "")
		}
	}
	// Gate 4: verify executable is an absolute path to a regular file.
	if exe == "" || !filepath.IsAbs(exe) {
		return fail(contract.Refused, "cannot resolve executable path")
	}
	info, err := os.Stat(exe)
	if err != nil || !info.Mode().IsRegular() {
		return fail(contract.Refused, "executable path must be a regular file")
	}
	// Gate 5: dry-run check exits before any asset downloads or writes.
	if checkOnly {
		return emit(updateResult{Outcome: contract.OK, Status: "would_update", CurrentVersion: current, TargetVersion: target, InstallMethod: "standalone", Executable: exe}, "")
	}
	// Gate 6: download SHA256SUMS and archive over hardened HTTPS.
	base := opts.DownloadBaseURL
	if base == "" {
		base = defaultDownloadBase
	}
	base, err = validateCheckUpdateURL(strings.TrimRight(base, "/"))
	if err != nil {
		return fail(contract.Refused, err.Error())
	}
	archiveName := "pr-guard_" + target + "_" + goos + "_" + goarch + ".tar.gz"
	var sumsBuf bytes.Buffer
	if outcome, problem := downloadTo(ctx, downloadClient(opts.HTTPClient, sumsTimeout, opts.AllowedDownloadHosts), base+"/v"+target+"/SHA256SUMS", &sumsBuf, maxSumsBytes); outcome != contract.OK {
		return fail(outcome, problem)
	}
	wantSum, err := parseSHA256Sums(sumsBuf.Bytes(), archiveName)
	if err != nil {
		return fail(contract.Refused, err.Error())
	}
	tmpDir, err := os.MkdirTemp("", "pr-guard-update-*")
	if err != nil {
		return fail(contract.Refused, "cannot create temporary update directory")
	}
	defer os.RemoveAll(tmpDir)
	archivePath := filepath.Join(tmpDir, archiveName)
	af, err := os.OpenFile(archivePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fail(contract.Refused, "cannot create temporary archive file")
	}
	hasher := sha256.New()
	outcome, problem := downloadTo(ctx, downloadClient(opts.HTTPClient, archiveTimeout, opts.AllowedDownloadHosts), base+"/v"+target+"/"+archiveName, io.MultiWriter(af, hasher), maxArchiveBytes)
	if err := af.Close(); outcome == contract.OK && err != nil {
		return fail(contract.Refused, "failed to close downloaded archive")
	}
	if outcome != contract.OK {
		return fail(outcome, problem)
	}
	// Gate 7: constant-time SHA-256 verification.
	if subtle.ConstantTimeCompare(hasher.Sum(nil), wantSum) != 1 {
		return fail(contract.Refused, "archive checksum verification failed")
	}
	// Gate 8: mandatory fail-closed build provenance attestation.
	verifyAtt := opts.VerifyAttestation
	if verifyAtt == nil {
		verifyAtt = defaultVerifyAttestation
	}
	if err := verifyAtt(ctx, archivePath, target); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return fail(contract.Canceled, "update canceled")
		}
		if opts.VerifyAttestation == nil && strings.Contains(err.Error(), "gh CLI") {
			return fail(contract.Refused, err.Error())
		}
		return fail(contract.Refused, "release provenance attestation verification failed")
	}
	// Gate 9: safe extraction and staging inside executable directory.
	root, err := os.OpenRoot(filepath.Dir(exe))
	if err != nil {
		return fail(contract.Refused, "cannot open executable directory")
	}
	defer root.Close()
	member := strings.TrimSuffix(archiveName, ".tar.gz") + "/pr-guard"
	tmpName, err := stageBinary(archivePath, member, root, info.Mode().Perm())
	if err != nil {
		return fail(contract.Refused, err.Error())
	}
	swapped := false
	defer func() {
		if !swapped {
			_ = root.Remove(tmpName)
		}
	}()
	// Gate 10: pre-swap version self-check.
	verifyBin := opts.VerifyBinary
	if verifyBin == nil {
		verifyBin = defaultVerifyBinary
	}
	if err := verifyBin(ctx, filepath.Join(filepath.Dir(exe), tmpName), target); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return fail(contract.Canceled, "update canceled")
		}
		return fail(contract.Refused, err.Error())
	}
	// Gate 11: atomic swap.
	if err := root.Rename(tmpName, filepath.Base(exe)); err != nil {
		return fail(contract.Refused, "failed to replace executable")
	}
	swapped = true
	return emit(updateResult{Outcome: contract.OK, Status: "updated", PreviousVersion: current, TargetVersion: target, InstallMethod: "standalone", Executable: exe}, "")
}
