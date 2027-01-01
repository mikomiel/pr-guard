// Package gitcmd runs Git in directories where an agent can edit files and
// configuration. The agent's settings must not steer Git.
//
// Git cannot skip the configuration file of a repository. So a Runner reads that
// file first and refuses every key that it does not know. It builds the
// environment of each call, names the repository itself and fixes some settings.
// A program that runs as the same account can still change files between that
// check and Git. It can replace pr-guard too, so this package does not try to
// stop it.
//
// An edited index (assume-unchanged, skip-worktree) can hide a change from Git.
// The snapshot of a workspace has to detect that, not this package (issue #125).
//
// The object files of a clone are trusted. A Runner does not check their content.
//
// It needs Linux or macOS and Git 2.41 or later, for --attr-source. An older Git
// refuses that option, so no command of a repository runs. A SHA-256 repository
// is refused, and so is a work tree with a checked-out submodule.
//
// Run, the only exported way to run a command, comes with the checks of the
// repository, in gitcmd.go.
package gitcmd

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mikomiel/pr-guard/internal/procgroup"
)

const (
	timeLimit = 4 * time.Minute // Below the adapter's limit for a read.
	// Between SIGTERM and SIGKILL. The backend itself gets 2 seconds, so this
	// leaves it time to end.
	stopGrace = time.Second
	maxOutput = 16 << 20
	// Cache bounds for verified repository config and worktree index digests.
	maxCacheEntries     = 256
	maxConfigCacheBytes = 64 << 10
	maxIndexCacheBytes  = 4 << 20
	// The empty tree. Git knows it in every SHA-1 repository.
	emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var (
	ErrNotSupported   = errors.New("running Git needs Linux or macOS")
	ErrOutputTooLarge = errors.New("output is too large")
)

// ExitError says that Git ran and failed. It has no text from Git, which can
// hold private data.
type ExitError struct {
	Command string
	Code    int // -1 after a signal.
}

func (e *ExitError) Error() string { return fmt.Sprintf("git %s: exit status %d", e.Command, e.Code) }

// Repo names the repository of a command. Git reads neither the .git file of the
// work tree nor the commondir file to find it. All paths are absolute.
type Repo struct {
	Dir      string // The private bare clone. Empty for a command without a repository.
	GitDir   string // Only with WorkTree: its directory below Dir/worktrees.
	WorkTree string
}

// Command is one Git call. Only pr-guard chooses its fields, never a client. Args
// and Config show in the process list, so put no secret in them.
type Command struct {
	Repo      Repo
	Args      []string // The subcommand first, such as "status". Name a remote by its URL.
	Stdin     []byte
	Index     string        // An index file instead of the one of the work tree.
	Config    []string      // More "key=value" settings. They win over the fixed ones.
	Env       []string      // More variables, such as an identity. They win too.
	MaxOutput int           // In bytes. Zero means 16 MiB.
	Limit     time.Duration // Of the run time. Zero means 4 minutes.
	Keep      *os.File      // Git and its children hold it open, such as a lock file.
}

type fileDigestKey struct {
	path   string
	sha256 [sha256.Size]byte
}

// Runner runs one Git executable.
type Runner struct {
	path        string
	limit       time.Duration
	cacheMu     sync.Mutex
	configCache map[fileDigestKey]struct{}
	indexCache  map[fileDigestKey][]string
}

// New takes the absolute path of Git.
func New(path string) (*Runner, error) {
	if !procgroup.Supported {
		return nil, ErrNotSupported
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("git needs an absolute path")
	}
	return &Runner{
		path:        path,
		limit:       timeLimit,
		configCache: make(map[fileDigestKey]struct{}),
		indexCache:  make(map[fileDigestKey][]string),
	}, nil
}

// bounded adds the time limit of one call to ctx. Zero means the limit of r.
func (r *Runner) bounded(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, cmp.Or(limit, r.limit))
}

// Settings that Git would otherwise take from a default, from an allowed key or
// from a configuration that comes with Git itself.
var fixed = []string{
	"core.hooksPath=" + os.DevNull, "core.fsmonitor=false", "core.attributesFile=" + os.DevNull,
	"core.excludesFile=" + os.DevNull, "core.useReplaceRefs=false",
	"core.commitGraph=false", // The file can give a commit other parents.
	"core.filemode=true", "core.symlinks=true", "core.ignorecase=false",
	"credential.helper=", // Empty resets the list of helpers.
	"gc.auto=0", "gc.autoDetach=false", "maintenance.auto=false", "maintenance.autoDetach=false",
	"submodule.recurse=false", "diff.ignoreSubmodules=dirty",
	// A diff would write the index, also with GIT_OPTIONAL_LOCKS=0.
	"diff.autoRefreshIndex=false",
}

func hasControl(v string) bool {
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validAbsPath(v string) bool {
	return v != "" && filepath.IsAbs(v) && !hasControl(v)
}

func validAbsPathList(v string) bool {
	if v == "" || hasControl(v) {
		return false
	}
	for part := range strings.SplitSeq(v, string(os.PathListSeparator)) {
		if !filepath.IsAbs(part) {
			return false
		}
	}
	return true
}

// environment is all that Git gets. Only validated TLS CA variables come from
// this process, and only for transport commands. With this HOME, Git and
// libcurl find no file of the user, such as .netrc. ssh takes the home
// directory from the account instead.
func environment(c Command) []string {
	return environmentWith(c, os.LookupEnv)
}

func environmentWith(c Command, lookup func(string) (string, bool)) []string {
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + os.DevNull, "XDG_CONFIG_HOME=" + os.DevNull, "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ATTR_NOSYSTEM=1", "GIT_TEMPLATE_DIR=",
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0",
	}
	if repo := c.Repo; repo.Dir != "" {
		gitDir := repo.Dir
		if repo.WorkTree != "" {
			gitDir = repo.GitDir
			env = append(env, "GIT_WORK_TREE="+repo.WorkTree)
		}
		env = append(env, "GIT_DIR="+gitDir, "GIT_COMMON_DIR="+repo.Dir)
	}
	if c.Index != "" {
		env = append(env, "GIT_INDEX_FILE="+c.Index)
	}
	switch c.Args[0] {
	case "fetch", "ls-remote", "push":
		for _, spec := range []struct {
			name  string
			valid func(string) bool
		}{
			{"SSL_CERT_FILE", validAbsPath},
			{"SSL_CERT_DIR", validAbsPathList},
			{"GIT_SSL_CAINFO", validAbsPath},
			{"GIT_SSL_CAPATH", validAbsPath},
		} {
			if v, ok := lookup(spec.name); ok && spec.valid(v) {
				env = append(env, spec.name+"="+v)
			}
		}
	default:
		// No transport at all, also not for a lazy fetch. This wins over every
		// configuration file. Some Git 2.41 and later ignore GIT_NO_LAZY_FETCH.
		env = append(env, "GIT_ALLOW_PROTOCOL=")
	}
	return append(env, c.Env...) // The last value of a name wins.
}

func arguments(c Command) []string {
	var args []string
	if c.Repo.Dir != "" {
		// Attributes come from the empty tree, so no .gitattributes file counts.
		args = append(args, "--attr-source="+emptyTree)
	}
	for _, setting := range slices.Concat(fixed, c.Config) {
		args = append(args, "-c", setting)
	}
	args = append(args, c.Args[0])
	switch c.Args[0] {
	case "status", "diff", "diff-index", "diff-files":
		// Unlike the setting, this also wins over .gitmodules. Git then never
		// runs inside a submodule.
		args = append(args, "--ignore-submodules=dirty")
	}
	return append(args, c.Args[1:]...)
}

// capped keeps output up to a limit. It takes the rest too, so that Git never
// blocks on it.
type capped struct {
	buf  bytes.Buffer
	max  int
	cut  bool
	stop func()
}

func (w *capped) Write(b []byte) (int, error) {
	if w.cut || w.buf.Len()+len(b) > w.max {
		w.cut = true
		w.stop()
	} else {
		w.buf.Write(b)
	}
	return len(b), nil
}

// execStream runs one command without any check, streaming stdout to the writer
// returned by newOut.
func (r *Runner) execStream(ctx context.Context, c Command, newOut func(stop func()) (io.Writer, func() bool)) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	out, cut := newOut(stop)
	cmd := exec.CommandContext(ctx, r.path, arguments(c)...)
	cmd.Env, cmd.Dir = environment(c), "/"
	if c.Keep != nil {
		cmd.ExtraFiles = []*os.File{c.Keep}
	}
	if c.Repo.Dir != "" {
		cmd.Dir = c.Repo.Dir
	}
	if c.Repo.WorkTree != "" {
		cmd.Dir = c.Repo.WorkTree
	}
	err := run(ctx, cmd, c.Stdin, out) // Stderr is discarded.
	var exit *exec.ExitError
	switch {
	case cut():
		return ErrOutputTooLarge
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &exit):
		return &ExitError{c.Args[0], exit.ExitCode()}
	}
	if err != nil {
		return fmt.Errorf("git %s: %w", c.Args[0], err)
	}
	return nil
}

// exec runs one command without any check.
func (r *Runner) exec(ctx context.Context, c Command) ([]byte, error) {
	var out *capped
	err := r.execStream(ctx, c, func(stop func()) (io.Writer, func() bool) {
		out = &capped{max: cmp.Or(c.MaxOutput, maxOutput), stop: stop}
		return out, func() bool { return out.cut }
	})
	var exit *ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	return out.buf.Bytes(), err
}
