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
// The object files of a clone are trusted. A Runner does not check their content.
//
// It needs Linux or macOS and Git 2.41 or later, for --attr-source. An older Git
// refuses that option, so no command of a repository runs. A SHA-256 repository
// is refused, and so is a work tree with a checked-out submodule.
package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	timeLimit = 4 * time.Minute // Below the adapter's limit for a read.
	// Between SIGTERM and SIGKILL. The backend itself gets 2 seconds, so this
	// leaves it time to end.
	stopGrace = time.Second
	maxOutput = 16 << 20
	// The empty tree. Git knows it in every SHA-1 repository.
	emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var (
	ErrNotSupported   = errors.New("running Git needs Linux or macOS")
	ErrUnsafe         = errors.New("the repository has a setting or file that pr-guard does not allow")
	ErrIndexLocked    = errors.New("index.lock exists: another Git process uses the index, or one ended without removing it")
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
	Args      []string // The subcommand first, such as "status".
	Stdin     []byte
	Index     string   // An index file instead of the one of the work tree.
	Config    []string // More "key=value" settings. They win over the fixed ones.
	Env       []string // More variables, such as an identity. They win too.
	MaxOutput int      // In bytes. Zero means 16 MiB.
}

// Runner runs one Git executable.
type Runner struct {
	path  string
	limit time.Duration
}

// New takes the absolute path of Git.
func New(path string) (*Runner, error) {
	if !supported {
		return nil, ErrNotSupported
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("git needs an absolute path")
	}
	return &Runner{path, timeLimit}, nil
}

// Run returns the standard output of Git. After an ExitError it returns the
// output too, because some commands report with it. After any other error it
// returns none, so a cut result never looks complete.
//
// The caller cancels ctx to stop Git, also when the backend gets SIGTERM. Run
// returns when the process group of Git is stopped, so wait for it before the
// process exits.
func (r *Runner) Run(ctx context.Context, c Command) ([]byte, error) {
	if len(c.Args) == 0 || c.Args[0] == "" || strings.HasPrefix(c.Args[0], "-") {
		return nil, errors.New("git needs a subcommand first")
	}
	repo := c.Repo
	for _, path := range []string{repo.Dir, repo.GitDir, repo.WorkTree, c.Index} {
		if path != "" && !filepath.IsAbs(path) {
			return nil, errors.New("git needs absolute paths")
		}
	}
	if (repo.GitDir == "") != (repo.WorkTree == "") || (repo.Dir == "" && repo.WorkTree != "") {
		return nil, errors.New("git needs a repository, and a work tree with its Git directory")
	}
	if c.Index == "" && repo.WorkTree != "" {
		c.Index = filepath.Join(repo.GitDir, "index")
	}
	ctx, cancel := context.WithTimeout(ctx, r.limit)
	defer cancel()
	if repo.Dir != "" {
		if err := r.check(ctx, repo.Dir); err != nil {
			return nil, err
		}
	}
	if locked(c.Index) {
		return nil, ErrIndexLocked
	}
	if repo.WorkTree != "" {
		if err := r.checkSubmodules(ctx, c); err != nil {
			return nil, err
		}
	}
	out, err := r.exec(ctx, c)
	if err != nil && locked(c.Index) {
		err = errors.Join(ErrIndexLocked, err)
	}
	return out, err
}

func locked(index string) bool {
	if index == "" {
		return false
	}
	_, err := os.Lstat(index + ".lock")
	return err == nil
}

// The keys that the configuration of a clone can have. None can run a program or
// redirect a request to another URL than the caller names. A fixed setting
// overrides those that could hide a change.
var allowed = []string{
	"core.repositoryformatversion", "core.filemode", "core.bare", "core.logallrefupdates",
	"core.ignorecase", "core.precomposeunicode", "core.symlinks",
	"remote.origin.url", "remote.origin.fetch",
}

// Files of a repository that hide changes or history, or add objects.
var refused = []string{"info/attributes", "info/exclude", "info/grafts", "objects/info/alternates", "shallow"}

// check refuses a clone that an agent, or anything else, has changed. Includes
// and worktree configuration need keys that are not allowed, so Git never reads
// those files.
func (r *Runner) check(ctx context.Context, dir string) error {
	for _, name := range refused {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrUnsafe, name)
		}
	}
	keys, err := r.exec(ctx, Command{Args: []string{"config", "--file", filepath.Join(dir, "config"),
		"--no-includes", "--name-only", "--list", "-z"}})
	if ctx.Err() != nil {
		return err // A stop says nothing about the clone.
	}
	if err != nil {
		return fmt.Errorf("%w: cannot read the configuration: %w", ErrUnsafe, err)
	}
	for key := range strings.SplitSeq(string(keys), "\x00") {
		if key != "" && !slices.Contains(allowed, key) {
			// The middle part can hold a URL with a password.
			return fmt.Errorf("%w: %s.%s", ErrUnsafe, key[:strings.Index(key, ".")], key[strings.LastIndex(key, ".")+1:])
		}
	}
	return nil
}

// checkSubmodules refuses a work tree with a repository at a submodule path. Some
// commands run Git inside it, with its own configuration. status and the diff
// commands never do, also if one appears after this check. add and commit can,
// so build an index with update-index.
func (r *Runner) checkSubmodules(ctx context.Context, c Command) error {
	c.Args, c.Stdin, c.MaxOutput = []string{"ls-files", "--stage", "-z"}, nil, 4*maxOutput
	entries, err := r.exec(ctx, c)
	if err != nil {
		return err
	}
	for entry := range bytes.SplitSeq(entries, []byte{0}) {
		info, path, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok || !bytes.HasPrefix(info, []byte("160000 ")) {
			continue
		}
		_, err := os.Lstat(filepath.Join(c.Repo.WorkTree, string(path), ".git"))
		// ENOTDIR: a file is at the path or above it, so no repository is there.
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return fmt.Errorf("%w: a submodule has a repository", ErrUnsafe)
		}
	}
	return nil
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

// environment is all that Git gets. Nothing comes from this process. With this
// HOME, Git and libcurl find no file of the user, such as .netrc. ssh takes the
// home directory from the account instead.
func environment(c Command) []string {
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

// exec runs one command without any check.
func (r *Runner) exec(ctx context.Context, c Command) ([]byte, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	out := &capped{max: c.MaxOutput, stop: stop}
	if out.max == 0 {
		out.max = maxOutput
	}
	cmd := exec.CommandContext(ctx, r.path, arguments(c)...)
	cmd.Env, cmd.Dir = environment(c), "/"
	if c.Repo.Dir != "" {
		cmd.Dir = c.Repo.Dir
	}
	if c.Repo.WorkTree != "" {
		cmd.Dir = c.Repo.WorkTree
	}
	cmd.Stdin, cmd.Stdout = bytes.NewReader(c.Stdin), out // Stderr is discarded.
	err := runGroup(cmd)
	var exit *exec.ExitError
	switch {
	case out.cut:
		err = ErrOutputTooLarge
	case err != nil && ctx.Err() != nil:
		err = ctx.Err()
	case errors.As(err, &exit):
		return out.buf.Bytes(), &ExitError{c.Args[0], exit.ExitCode()}
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", c.Args[0], err)
	}
	return out.buf.Bytes(), nil
}
