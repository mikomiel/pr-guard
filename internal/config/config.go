// Package config reads the configuration file of the built-in backend. It uses
// all of the file or nothing. Its errors name a line or a key, never a value.
package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/pelletier/go-toml/v2"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge/open"
)

const (
	maxSize                            = 64 << 10
	defaultArchiveMB, maxArchiveMB     = 64, 1024
	defaultArchiveDays, maxArchiveDays = 30, 3650
	defaultWorkspaces                  = 20
	maxWorkspaces                      = 1000
	maxRecreatable, maxRecreatablePath = 50, 255
	// DefaultMaxPrograms and DefaultMaxWaits are the adapter's default concurrency limits.
	DefaultMaxPrograms = 16
	DefaultMaxWaits    = 8
	// MaxProgramsLimit and MaxWaitsLimit are the hard upper bounds for adapter concurrency limits.
	MaxProgramsLimit = 128
	MaxWaitsLimit    = MaxProgramsLimit - 1
)

// Config is the content of a valid file.
type Config struct {
	// StateDir is a clean absolute path, or empty if the file does not set it.
	StateDir string
	// ArchiveLimit is the size of one archive in bytes, and ArchiveAge is how long
	// it stays.
	ArchiveLimit int64
	ArchiveAge   time.Duration
	// MaxPrograms and MaxWaits limit concurrent backend processes per adapter.
	MaxPrograms int
	MaxWaits    int
	// WorkspaceDir is like StateDir and never equal to, inside or around it.
	WorkspaceDir string
	Principal    string // An alias, or empty.
	Forge        *Forge // nil without [forge]
	Checks       []Check
	Repositories []Repository
}

// Repository is one entry of [[repositories]].
type Repository struct {
	Alias string
	// Set only with [forge]: Repository is a name on the forge, RequiredChecks can
	// be empty.
	Repository     string
	RequiredChecks []string
	// Set only with [forge]. Checks are names in Config.Checks, in their order.
	Checks []string
	// SecretScan is a name in Checks, SecretScanOff or "": no choice.
	SecretScan string
	// Text is the name in Config.Checks of the command that writes the texts of
	// a publication, or "": the texts of the caller.
	Text string
	// WorkspaceDir is an optional per-repository workspace directory, like
	// Config.WorkspaceDir.
	WorkspaceDir string
	// TargetBranch is without "refs/heads/".
	TargetBranch  string
	MaxWorkspaces int
	// WaitingChecks are names whose pending means that somebody else is at work.
	WaitingChecks []string
	// StartLimit is the time without a change of the pull request after which a
	// required check that has not started no longer counts as running. 0: no limit.
	StartLimit time.Duration
	// Recreatable are names, or paths with "/", of ignored files and directories
	// that can be created again.
	Recreatable []string
	// DeleteLandedBranch lets retire delete the remote branch of landed work.
	DeleteLandedBranch bool
	// Inputs are declared values a publication can accept from the client.
	Inputs []Input
}

// WorkspaceDirFor returns the workspace directory configured for alias, falling
// back to c.WorkspaceDir when the repository sets no override.
func (c *Config) WorkspaceDirFor(alias string) string {
	for _, r := range c.Repositories {
		if r.Alias == alias && r.WorkspaceDir != "" {
			return r.WorkspaceDir
		}
	}
	return c.WorkspaceDir
}

// HasWorkspaceDir reports whether a top-level or per-repository workspace_dir
// is configured.
func (c *Config) HasWorkspaceDir() bool {
	if c.WorkspaceDir != "" {
		return true
	}
	for _, r := range c.Repositories {
		if r.WorkspaceDir != "" {
			return true
		}
	}
	return false
}

// WorkspaceDirs returns the per-repository workspace_dir overrides keyed by
// repository alias, or nil when none are configured.
func (c *Config) WorkspaceDirs() map[string]string {
	var dirs map[string]string
	for _, r := range c.Repositories {
		if r.WorkspaceDir == "" {
			continue
		}
		if dirs == nil {
			dirs = make(map[string]string)
		}
		dirs[r.Alias] = r.WorkspaceDir
	}
	return dirs
}

// A key from the file is shown only in this form. Another one could be a
// misplaced secret.
var plainKey = regexp.MustCompile(`^[a-z_-]{1,32}$`)

// Load opens the file once and checks what it has opened, so the path cannot
// change between the check and the read. It follows symlinks.
func Load(path string) (*Config, error) {
	f, err := os.OpenFile(path, openFlags, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errors.New("the configuration file does not exist")
	case err != nil: // The text of err has the path.
		return nil, errors.New("cannot open the configuration file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("the configuration file is not a regular file")
	}
	if err := checkOwner(info); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, errors.New("cannot read the configuration file")
	}
	if len(raw) > maxSize {
		return nil, errors.New("the configuration file is larger than 64 KiB")
	}
	return parse(raw)
}

// parse decodes into a map and checks the keys itself. Decoding into a struct
// ignores the case of a key, so "Version" could replace "version".
func parse(raw []byte) (*Config, error) {
	var doc map[string]any
	if err := toml.Unmarshal(raw, &doc); err != nil {
		return nil, syntaxError(err)
	}
	// First, because another version can have other keys.
	switch version, found := doc["version"]; {
	case !found:
		return nil, errors.New("key version is missing")
	case version != int64(1):
		return nil, errors.New("key version must be the number 1")
	}
	if err := knownKeys(doc, "", "version", "state_dir", "workspace_dir", "principal", "archive_limit_mb", "archive_days", "max_programs", "max_waits", "forge", "checks", "repositories"); err != nil {
		return nil, err
	}
	cfg := &Config{}
	var err error
	if cfg.StateDir, err = directory(doc, "state_dir", ""); err != nil {
		return nil, err
	}
	if cfg.WorkspaceDir, err = directory(doc, "workspace_dir", ""); err != nil {
		return nil, err
	}
	if cfg.StateDir != "" && cfg.WorkspaceDir != "" &&
		(within(cfg.StateDir, cfg.WorkspaceDir) || within(cfg.WorkspaceDir, cfg.StateDir)) {
		return nil, errors.New("key workspace_dir must not be equal to, inside or around state_dir")
	}
	megabytes, err := number(doc, "archive_limit_mb", 1, defaultArchiveMB, maxArchiveMB)
	if err != nil {
		return nil, err
	}
	days, err := number(doc, "archive_days", 1, defaultArchiveDays, maxArchiveDays)
	if err != nil {
		return nil, err
	}
	programs, err := number(doc, "max_programs", 2, DefaultMaxPrograms, MaxProgramsLimit)
	if err != nil {
		return nil, err
	}
	waits, err := number(doc, "max_waits", 1, DefaultMaxWaits, MaxWaitsLimit)
	if err != nil {
		return nil, err
	}
	if waits >= programs {
		return nil, errors.New("key max_waits must be less than max_programs")
	}
	cfg.ArchiveLimit, cfg.ArchiveAge = megabytes<<20, time.Duration(days)*24*time.Hour
	cfg.MaxPrograms, cfg.MaxWaits = int(programs), int(waits)
	if value, found := doc["principal"]; found {
		name, ok := value.(string)
		if !ok || !contract.IsAlias(name) {
			return nil, errors.New("key principal must have the form of a repository alias")
		}
		cfg.Principal = name
	}
	if value, found := doc["forge"]; found {
		parsed, err := parseForge(value)
		if err != nil {
			return nil, err
		}
		cfg.Forge = parsed
	}
	if value, found := doc["checks"]; found {
		checks, err := parseChecks(value)
		if err != nil {
			return nil, err
		}
		cfg.Checks = checks
	}
	value, found := doc["repositories"]
	list, isList := value.([]any)
	if found && !isList {
		return nil, errors.New("key repositories must be a list of [[repositories]] tables")
	}
	seen, repositories := map[string]bool{}, map[string]bool{}
	var repoWorkDirs []string
	for i, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("key repositories must be a list of [[repositories]] tables")
		}
		where := fmt.Sprintf(" in entry %d of repositories", i+1)
		if err := knownKeys(entry, where, "alias", "workspace_dir", "repository", "required_checks", "checks", "secret_scan", "text", "target_branch", "max_workspaces", "waiting_checks", "start_limit_seconds", "recreatable", "delete_landed_branch", "inputs"); err != nil {
			return nil, err
		}
		alias, ok := entry["alias"].(string)
		switch {
		case entry["alias"] == nil:
			return nil, errors.New("key alias is missing" + where)
		case !ok || !contract.IsAlias(alias):
			return nil, errors.New("key alias" + where + " is not a repository alias")
		case seen[alias]:
			return nil, errors.New("key alias" + where + " repeats an earlier alias")
		}
		seen[alias] = true
		next := Repository{Alias: alias}
		if next.WorkspaceDir, err = directory(entry, "workspace_dir", where); err != nil {
			return nil, err
		}
		if next.WorkspaceDir != "" {
			if cfg.StateDir != "" && (within(cfg.StateDir, next.WorkspaceDir) || within(next.WorkspaceDir, cfg.StateDir)) {
				return nil, errors.New("key workspace_dir" + where + " must not be equal to, inside or around state_dir")
			}
			if cfg.WorkspaceDir != "" && cfg.WorkspaceDir != next.WorkspaceDir &&
				(within(cfg.WorkspaceDir, next.WorkspaceDir) || within(next.WorkspaceDir, cfg.WorkspaceDir)) {
				return nil, errors.New("key workspace_dir" + where + " must not be inside or around workspace_dir")
			}
			for _, prev := range repoWorkDirs {
				if prev != next.WorkspaceDir && (within(prev, next.WorkspaceDir) || within(next.WorkspaceDir, prev)) {
					return nil, errors.New("key workspace_dir" + where + " must not be inside or around another repository's workspace_dir")
				}
			}
			repoWorkDirs = append(repoWorkDirs, next.WorkspaceDir)
		}
		if cfg.Forge == nil {
			for _, key := range []string{"repository", "required_checks", "checks", "secret_scan", "text", "target_branch", "max_workspaces", "waiting_checks", "start_limit_seconds", "recreatable", "delete_landed_branch", "inputs"} {
				if _, found := entry[key]; found {
					return nil, errors.New("key " + key + where + " needs a [forge] table")
				}
			}
		} else {
			name, _ := entry["repository"].(string) // "" has no valid form.
			form := open.CheckRepository(cfg.Forge.Kind, name)
			// Names that differ only in case can mean one repository.
			switch {
			case entry["repository"] == nil:
				return nil, errors.New("key repository is missing" + where)
			case form != nil:
				return nil, errors.New("key repository" + where + " is " + form.Error())
			case repositories[strings.ToLower(name)]:
				return nil, errors.New("key repository" + where + " repeats an earlier repository")
			}
			repositories[strings.ToLower(name)] = true
			next.Repository = name
			if value, found := entry["required_checks"]; found {
				names, ok := texts(value)
				if !ok || !isCheckList(names) {
					return nil, errors.New("key required_checks" + where + " must be a list of 1 to 50 different check names without space at the start or end")
				}
				next.RequiredChecks = names
			}
			if err := parseWaiting(entry, where, &next); err != nil {
				return nil, err
			}
			if err := parseScan(entry, where, cfg.Checks, &next); err != nil {
				return nil, err
			}
			next.TargetBranch, next.MaxWorkspaces = "main", defaultWorkspaces
			if value, found := entry["target_branch"]; found {
				branch, ok := value.(string)
				if !ok || !IsBranch(branch) {
					return nil, errors.New("key target_branch" + where + " is not a Git branch name")
				}
				next.TargetBranch = branch
			}
			if value, found := entry["max_workspaces"]; found {
				number, ok := value.(int64)
				if !ok || number < 1 || number > maxWorkspaces {
					return nil, errors.New("key max_workspaces" + where + " must be a number from 1 to 1000")
				}
				next.MaxWorkspaces = int(number)
			}
			if value, found := entry["recreatable"]; found {
				names, ok := texts(value)
				if !ok || !isPathList(names) {
					return nil, errors.New("key recreatable" + where + " must be a list of 1 to 50 different names or relative paths " +
						"of at most 255 bytes, without wildcards, backslashes, control characters, a / at the start or end, or a . or .. or .git part")
				}
				next.Recreatable = names
			}
			if err := parseDelete(entry, where, cfg.Forge, &next); err != nil {
				return nil, err
			}
			if err := parseInputs(entry, where, &next); err != nil {
				return nil, err
			}
		}
		cfg.Repositories = append(cfg.Repositories, next)
	}
	return cfg, nil
}

// number returns the value of an optional key that is a number from least to most.
func number(doc map[string]any, key string, least, standard, most int64) (int64, error) {
	value, found := doc[key]
	if !found {
		return standard, nil
	}
	n, ok := value.(int64)
	if !ok || n < least || n > most {
		return 0, fmt.Errorf("key %s must be a number from %d to %d", key, least, most)
	}
	return n, nil
}

// directory returns the value of an optional key that names a directory.
func directory(doc map[string]any, key, where string) (string, error) {
	value, found := doc[key]
	if !found {
		return "", nil
	}
	dir, ok := value.(string)
	if !ok || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.ContainsRune(dir, 0) {
		return "", errors.New("key " + key + where + " must be an absolute path without . or .. parts and without a trailing separator")
	}
	return dir, nil
}

// within reports whether path is dir or is inside it. Links are not followed.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// IsBranch applies the rules of "git check-ref-format --branch".
func IsBranch(name string) bool {
	if name == "" || name == "HEAD" || name[0] == '-' || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r == 0x7f || strings.ContainsRune(`~^:?*[\`, r) }) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part[0] == '.' || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func isPathList(names []string) bool {
	for i, name := range names {
		if len(name) > maxRecreatablePath || slices.Contains(names[:i], name) ||
			strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || strings.ContainsRune(`\*?[`, r) }) {
			return false
		}
		for part := range strings.SplitSeq(name, "/") {
			if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
				return false
			}
		}
	}
	return len(names) >= 1 && len(names) <= maxRecreatable
}

func knownKeys(table map[string]any, where string, known ...string) error {
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if slices.Contains(known, key) {
			continue
		}
		if !plainKey.MatchString(key) {
			return errors.New("unknown key" + where + ", not shown because of its form")
		}
		return errors.New("unknown key " + key + where)
	}
	return nil
}

// syntaxError keeps only the line and the key of an error of the library. Its
// text can quote the file.
func syntaxError(err error) error {
	var decode *toml.DecodeError
	if !errors.As(err, &decode) {
		return errors.New("the file is not valid TOML")
	}
	line, _ := decode.Position()
	problem := "the file is not valid TOML"
	if strings.Contains(decode.Error(), "already") {
		problem = "defined more than once"
	}
	key := decode.Key()
	if len(key) == 0 || len(key) > 4 || slices.ContainsFunc(key, func(part string) bool { return !plainKey.MatchString(part) }) {
		return fmt.Errorf("line %d: %s", line, problem)
	}
	return fmt.Errorf("line %d, key %s: %s", line, strings.Join(key, "."), problem)
}
