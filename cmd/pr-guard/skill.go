package main

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/plugin"
)

type installSkillResult struct {
	Outcome contract.Outcome `json:"outcome"`
	Target  string           `json:"target"`
	Path    string           `json:"path"`
	Bytes   int              `json:"bytes"`
}

var skillTargetDirs = map[string]string{
	"claude":   filepath.Join(".claude", "skills", "pr-guard"),
	"codex":    filepath.Join(".codex", "skills", "pr-guard"),
	"opencode": filepath.Join(".config", "opencode", "skills", "pr-guard"),
	"cursor":   filepath.Join(".cursor", "skills", "pr-guard"),
	"pi":       filepath.Join(".pi", "agent", "skills", "pr-guard"),
}

func installSkill(args []string) (any, contract.Outcome, string) {
	var target, dir string
	var force, sawTarget, sawDir bool
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--target":
			if sawTarget || i+1 == len(args) {
				msg := "use --target only once"
				if !sawTarget {
					msg = "--target needs a name"
				}
				return nil, contract.Invalid, msg + helpHint
			}
			target, sawTarget, i = args[i+1], true, i+1
		case "--dir":
			if sawDir || i+1 == len(args) {
				msg := "use --dir only once"
				if !sawDir {
					msg = "--dir needs a path"
				}
				return nil, contract.Invalid, msg + helpHint
			}
			dir, sawDir, i = args[i+1], true, i+1
		case "--force":
			force = true
		default:
			if strings.HasPrefix(args[i], "--target=") {
				return nil, contract.Invalid, "write --target and the name as two arguments" + helpHint
			}
			if strings.HasPrefix(args[i], "--dir=") {
				return nil, contract.Invalid, "write --dir and the path as two arguments" + helpHint
			}
			if strings.HasPrefix(args[i], "--force=") {
				return nil, contract.Invalid, "--force takes no value" + helpHint
			}
			return nil, contract.Invalid, "unexpected argument" + helpHint
		}
	}
	if !sawTarget {
		return nil, contract.Invalid, "--target is required" + helpHint
	}
	rel, ok := skillTargetDirs[target]
	if !ok {
		return nil, contract.Invalid, "--target must be claude, codex, opencode, cursor or pi" + helpHint
	}
	refused := map[string]contract.Outcome{"outcome": contract.Refused}
	var destDir, checkFrom string
	if sawDir {
		if !filepath.IsAbs(dir) {
			return nil, contract.Invalid, "--dir must be an absolute path" + helpHint
		}
		destDir = filepath.Clean(dir)
	} else {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return refused, contract.Refused, "cannot determine home directory"
		}
		destDir, checkFrom = filepath.Join(home, rel), home
	}
	if err := ensureRealDir(destDir, checkFrom); err != nil {
		return refused, contract.Refused, err.Error()
	}
	dest, err := writeSkillFile(destDir, force)
	if err != nil {
		return refused, contract.Refused, err.Error()
	}
	return installSkillResult{contract.OK, target, dest, len(plugin.Skill)}, contract.OK, ""
}

func checkRealDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return err
		}
		return errors.New("cannot inspect skill directory")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("skill directory must not be a symlink")
	}
	if !info.IsDir() {
		return errors.New("skill directory path is not a directory")
	}
	return nil
}

// ensureRealDir rejects symlinks and non-directories without tripping on
// OS-level links above a custom temp dir (such as /var -> /private/var).
func ensureRealDir(absDir, checkFrom string) error {
	if checkFrom != "" {
		if err := checkRealDir(checkFrom); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errors.New("skill base directory is missing")
			}
			return err
		}
		rel, _ := filepath.Rel(checkFrom, absDir)
		cur := checkFrom
		for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
			cur = filepath.Join(cur, part)
			if err := checkRealDir(cur); errors.Is(err, os.ErrNotExist) {
				if os.Mkdir(cur, 0o755) != nil {
					return errors.New("cannot create skill directory")
				}
			} else if err != nil {
				return err
			}
		}
		return nil
	}
	var missing []string
	cur := absDir
	for {
		err := checkRealDir(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return errors.New("cannot inspect skill directory")
		}
		missing, cur = append(missing, filepath.Base(cur)), parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		cur = filepath.Join(cur, missing[i])
		if os.Mkdir(cur, 0o755) != nil {
			return errors.New("cannot create skill directory")
		}
	}
	return nil
}

func writeSkillFile(destDir string, force bool) (string, error) {
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return "", errors.New("cannot open skill directory")
	}
	defer root.Close()
	if info, err := root.Lstat("SKILL.md"); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("skill file must not be a symlink")
		}
		if !info.Mode().IsRegular() {
			return "", errors.New("skill file path is not a regular file")
		}
		if !force {
			return "", errors.New("skill file already exists; pass --force to overwrite")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("cannot inspect skill file")
	}
	tmp := ".skill-" + strings.ToLower(rand.Text()) + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", errors.New("cannot create temporary skill file")
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = root.Remove(tmp)
		}
	}()
	if _, err := f.WriteString(plugin.Skill); err != nil {
		_ = f.Close()
		return "", errors.New("cannot write temporary skill file")
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return "", errors.New("cannot finalize temporary skill file")
	}
	if err := root.Rename(tmp, "SKILL.md"); err != nil {
		return "", errors.New("cannot replace skill file")
	}
	renamed = true
	return filepath.Join(destDir, "SKILL.md"), nil
}
