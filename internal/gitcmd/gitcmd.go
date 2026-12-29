package gitcmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	var (
		key       fileDigestKey
		data      []byte
		cacheable bool
	)
	if buf, sum, ok := readRegularFileBytes(config, maxConfigCacheBytes); ok {
		key, data, cacheable = fileDigestKey{path: config, sha256: sum}, buf, true
		if _, hit := cacheGet(&r.cacheMu, r.configCache, key); hit {
			return nil
		}
	}
	// Verify a private snapshot of the exact bytes hashed so a concurrent
	// swap or ABA rewrite on disk cannot bind an unverified digest.
	configTarget := config
	if cacheable {
		if tmp, cleanup, err := writeSnapshot("pr-guard-cfg-*", data); err == nil {
			defer cleanup()
			configTarget = tmp
		} else {
			cacheable = false
		}
	}
	keys, err := r.exec(ctx, Command{Args: []string{"config", "--file", configTarget,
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
	if cacheable {
		cachePut(&r.cacheMu, &r.configCache, key, struct{}{})
	}
	return nil
}

const (
	maxSubmoduleEntry = 64 << 10
	submodulePrefix   = "160000 "
)

// submoduleScanner parses NUL-terminated `git ls-files --stage -z` records in
// place, rejecting any single entry larger than maxEntry bytes or aggregate
// submodule path bytes larger than maxTotal.
type submoduleScanner struct {
	maxEntry   int
	maxTotal   int
	totalBytes int
	entryLen   int
	cur        []byte
	skip       bool
	paths      []string
	cut        bool
	stop       func()
}

func (w *submoduleScanner) Write(b []byte) (int, error) {
	total := len(b)
	for len(b) > 0 && !w.cut {
		end := bytes.IndexByte(b, 0)
		chunk := b
		if end >= 0 {
			chunk = b[:end]
		}
		if w.entryLen+len(chunk) > w.maxEntry {
			w.cut = true
			if w.stop != nil {
				w.stop()
			}
			return total, nil
		}
		w.entryLen += len(chunk)
		if !w.skip {
			w.cur = append(w.cur, chunk...)
			prefixLen := min(len(w.cur), len(submodulePrefix))
			if string(w.cur[:prefixLen]) != submodulePrefix[:prefixLen] {
				w.skip = true
				w.cur = w.cur[:0]
			}
		}
		if end < 0 {
			break
		}
		w.finishEntry()
		b = b[end+1:]
	}
	return total, nil
}

func (w *submoduleScanner) finish() {
	if !w.cut && w.entryLen > 0 {
		w.finishEntry()
	}
}

func (w *submoduleScanner) finishEntry() {
	if !w.skip {
		if info, path, ok := bytes.Cut(w.cur, []byte{'\t'}); ok && bytes.HasPrefix(info, []byte(submodulePrefix)) {
			if w.maxTotal > 0 && w.totalBytes+len(path) > w.maxTotal {
				w.cut = true
				if w.stop != nil {
					w.stop()
				}
				return
			}
			w.totalBytes += len(path)
			w.paths = append(w.paths, string(path))
		}
	}
	w.entryLen, w.cur, w.skip = 0, w.cur[:0], false
}

// checkSubmodules refuses a work tree with a repository at a submodule path. Some
// commands run Git inside it, with its own configuration. status and the diff
// commands never do, also if one appears after this check.
func (r *Runner) checkSubmodules(ctx context.Context, c Command) error {
	var (
		key       fileDigestKey
		data      []byte
		cacheable bool
	)
	if c.Index != "" && !overridesIndexEnv(c.Env) && !hasSplitIndex(c.Repo.GitDir) {
		if buf, sum, ok := readRegularFileBytes(c.Index, maxIndexCacheBytes); ok {
			key, data, cacheable = fileDigestKey{path: c.Index, sha256: sum}, buf, true
			if paths, hit := cacheGet(&r.cacheMu, r.indexCache, key); hit {
				return checkSubmodulePaths(c.Repo.WorkTree, paths)
			}
		}
	}
	// Parse a private snapshot of the exact bytes hashed to prevent ABA swaps.
	if cacheable {
		if tmp, cleanup, err := writeSnapshot("pr-guard-idx-*", data); err == nil {
			defer cleanup()
			c.Index = tmp
		} else {
			cacheable = false
		}
	}
	c.Args, c.Stdin, c.MaxOutput = []string{"ls-files", "--stage", "-z"}, nil, 0
	var scan *submoduleScanner
	err := r.execStream(ctx, c, func(stop func()) (io.Writer, func() bool) {
		scan = &submoduleScanner{maxEntry: maxSubmoduleEntry, maxTotal: maxOutput, stop: stop}
		return scan, func() bool { return scan.cut }
	})
	if err != nil {
		return err
	}
	scan.finish()
	if scan.cut {
		return ErrOutputTooLarge
	}
	if err := checkSubmodulePaths(c.Repo.WorkTree, scan.paths); err != nil {
		return err
	}
	if cacheable && !hasSplitIndex(c.Repo.GitDir) {
		cachePut(&r.cacheMu, &r.indexCache, key, slices.Clone(scan.paths))
	}
	return nil
}

func checkSubmodulePaths(workTree string, paths []string) error {
	for _, sub := range paths {
		_, err := os.Lstat(filepath.Join(workTree, sub, ".git"))
		// ENOTDIR: a file is at the path or above it, so no repository is there.
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return fmt.Errorf("%w: a submodule has a repository", ErrUnsafe)
		}
	}
	return nil
}

// readRegularFileBytes reads and hashes path without following symlinks at the
// final component, returning ok=false if missing, non-regular, larger than
// maxBytes, or swapped.
func readRegularFileBytes(path string, maxBytes int64) ([]byte, [sha256.Size]byte, bool) {
	var sum [sha256.Size]byte
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, sum, false
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, sum, false
	}
	defer root.Close()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil, sum, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(info, fi) || fi.Size() > maxBytes {
		return nil, sum, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, sum, false
	}
	return data, sha256.Sum256(data), true
}

func writeSnapshot(pattern string, data []byte) (string, func(), error) {
	dir, err := os.MkdirTemp("", pattern)
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "snapshot")
	if err := os.WriteFile(path, data, 0600); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return path, func() { os.RemoveAll(dir) }, nil
}

func hasSplitIndex(gitDir string) bool {
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		return strings.HasPrefix(e.Name(), "sharedindex.")
	})
}

func overridesIndexEnv(env []string) bool {
	return slices.ContainsFunc(env, func(e string) bool {
		return strings.HasPrefix(e, "GIT_INDEX_FILE=") || strings.HasPrefix(e, "GIT_DIR=") ||
			strings.HasPrefix(e, "GIT_COMMON_DIR=") || strings.HasPrefix(e, "GIT_WORK_TREE=")
	})
}

func cacheGet[V any](mu *sync.Mutex, m map[fileDigestKey]V, key fileDigestKey) (V, bool) {
	mu.Lock()
	defer mu.Unlock()
	v, ok := m[key]
	return v, ok
}

func cachePut[V any](mu *sync.Mutex, m *map[fileDigestKey]V, key fileDigestKey, val V) {
	mu.Lock()
	defer mu.Unlock()
	if *m == nil {
		*m = make(map[fileDigestKey]V)
	}
	if _, ok := (*m)[key]; !ok && len(*m) >= maxCacheEntries {
		clear(*m)
	}
	(*m)[key] = val
}
