package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

var (
	ErrUnsafe      = errors.New("the repository has a setting or file that pr-guard does not allow")
	ErrIndexLocked = errors.New("index.lock exists: another Git process uses the index, or one ended without removing it")
	errSubcommand  = errors.New("pr-guard does not run this git subcommand")
	errArgument    = errors.New("pr-guard does not pass this argument to git")
)

// The subcommands that Run accepts. A repository inside a work tree or a clone has
// its own configuration, which can name a program. commit, checkout, switch and
// rebase were shown to run Git inside it: .gitmodules wins over the fixed
// settings. merge-tree and diff can read its objects, and a partial clone then
// fetches a missing one, so environment allows no protocol. A new subcommand needs
// proof that it runs no such program. add and stash, for example, have no proof.
// prune and repack run only on bare clones (never with a work tree or no repo).
var subcommands = []string{
	"cat-file", "check-attr", "commit-tree", "diff", "diff-files", "diff-index", "fetch",
	"for-each-ref", "hash-object", "init", "log", "ls-files", "ls-remote", "ls-tree",
	"merge-base", "merge-tree", "prune", "push", "read-tree", "repack", "rev-list", "rev-parse", "status",
	"update-index", "update-ref", "worktree", "write-tree",
}

// Long options that make Git run inside a submodule, or run another program.
var refusedOptions = []string{
	"submodule", "recurse-submodules", "receive-pack", "upload-pack", "exec", "ext-diff", "textconv",
}

// accept refuses a command that pr-guard must not run.
func accept(c Command) error {
	if len(c.Args) == 0 || !slices.Contains(subcommands, c.Args[0]) {
		return errSubcommand
	}
	if (c.Args[0] == "prune" || c.Args[0] == "repack") && (c.Repo.Dir == "" || c.Repo.WorkTree != "") {
		return errSubcommand
	}
	options := refusedOptions
	if c.Repo.WorkTree != "" {
		// These would win over the option that arguments adds, or cancel it.
		options = append(slices.Clip(options), "ignore-submodules", "no-ignore-submodules")
	}
	for _, arg := range c.Args[1:] {
		long, ok := strings.CutPrefix(arg, "--")
		if !ok || long == "" {
			continue
		}
		name, _, _ := strings.Cut(long, "=")
		// Some commands accept any abbreviation of an option.
		if slices.ContainsFunc(options, func(option string) bool {
			return strings.HasPrefix(option, name) || strings.HasPrefix(name, option)
		}) {
			return errArgument
		}
	}
	return nil
}

// Run returns the standard output of Git. After an ExitError it returns the
// output too, because some commands report with it. After any other error it
// returns none, so a cut result never looks complete.
//
// The caller cancels ctx to stop Git, also when the backend gets SIGTERM. Run
// returns when the process group of Git is stopped, so wait for it before the
// process exits.
func (r *Runner) Run(ctx context.Context, c Command) ([]byte, error) {
	if err := accept(c); err != nil {
		return nil, err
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
	ctx, cancel := r.bounded(ctx, c.Limit)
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
// define a remote. A fixed setting overrides those that could hide a change.
var allowed = []string{
	"core.repositoryformatversion", "core.filemode", "core.bare", "core.logallrefupdates",
	"core.ignorecase", "core.precomposeunicode", "core.symlinks",
}

// Files of a repository that hide changes or history, add objects or define
// remotes.
var refused = []string{
	"info/attributes", "info/exclude", "info/grafts", "objects/info/alternates", "shallow",
	"remotes", "branches",
}

// check refuses a clone that an agent, or anything else, has changed. Includes
// and worktree configuration need keys that are not allowed, so Git never reads
// those files.
func (r *Runner) check(ctx context.Context, dir string) error {
	for _, name := range refused {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrUnsafe, name)
		}
	}
	config := filepath.Join(dir, "config")
	// Git would wait on a FIFO until the time limit.
	if info, err := os.Lstat(config); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: the configuration is not a regular file", ErrUnsafe)
	}
	keys, err := r.exec(ctx, Command{Args: []string{"config", "--file", config,
		"--no-includes", "--name-only", "--list", "-z"}})
	if ctx.Err() != nil {
		return err // A stop says nothing about the clone.
	}
	if err != nil {
		return fmt.Errorf("%w: cannot read the configuration: %w", ErrUnsafe, err)
	}
	for key := range strings.SplitSeq(string(keys), "\x00") {
		if key != "" && !slices.Contains(allowed, key) {
			// The middle part can hold a URL with a password. A key that stands
			// before any section has no dot.
			if i, j := strings.Index(key, "."), strings.LastIndex(key, "."); i < j {
				key = key[:i] + key[j:]
			}
			return fmt.Errorf("%w: %s", ErrUnsafe, key)
		}
	}
	return nil
}

// checkSubmodules refuses a work tree with a repository at a submodule path. Some
// commands run Git inside it, with its own configuration. status and the diff
// commands never do, also if one appears after this check.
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
