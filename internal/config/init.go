package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/open"
)

const defaultStarterTokenFile = "/path/to/forge-token"

// InitOptions configures a starter configuration file for pr-guard.
type InitOptions struct {
	ForgeKind    string
	ForgeURL     string
	Alias        string
	Repository   string
	TokenFile    string
	StateDir     string
	WorkspaceDir string
	Principal    string
}

// StarterTemplate validates opts and renders a version 1 TOML starter file.
// It checks the rendered TOML with parse before returning it.
func StarterTemplate(opts InitOptions) (string, error) {
	if err := forge.CheckKind(opts.ForgeKind); err != nil {
		return "", errors.New("forge kind " + err.Error())
	}
	address := opts.ForgeURL
	if opts.ForgeKind == forge.GitHub && address == "" {
		address = "https://github.com"
	}
	if err := forge.CheckAddress(opts.ForgeKind, address); err != nil {
		return "", errors.New("forge URL " + err.Error())
	}
	if !contract.IsAlias(opts.Alias) {
		return "", errors.New("alias must be a valid repository alias")
	}
	if err := open.CheckRepository(opts.ForgeKind, opts.Repository); err != nil {
		return "", errors.New("repository is " + err.Error())
	}
	tokenFile := opts.TokenFile
	if tokenFile == "" {
		tokenFile = defaultStarterTokenFile
	}
	if err := checkInitPath(tokenFile, "token file"); err != nil {
		return "", err
	}
	if opts.StateDir != "" {
		if err := checkInitPath(opts.StateDir, "state_dir"); err != nil {
			return "", err
		}
	}
	if opts.WorkspaceDir != "" {
		if err := checkInitPath(opts.WorkspaceDir, "workspace_dir"); err != nil {
			return "", err
		}
	}
	if opts.StateDir != "" && opts.WorkspaceDir != "" &&
		(within(opts.StateDir, opts.WorkspaceDir) || within(opts.WorkspaceDir, opts.StateDir)) {
		return "", errors.New("workspace_dir must not be equal to, inside or around state_dir")
	}
	if opts.Principal != "" && !contract.IsAlias(opts.Principal) {
		return "", errors.New("principal must have the form of a repository alias")
	}

	var b strings.Builder
	b.WriteString("version = 1\n")
	if opts.StateDir != "" {
		b.WriteString("state_dir = " + strconv.Quote(opts.StateDir) + "\n")
	}
	if opts.WorkspaceDir != "" {
		b.WriteString("workspace_dir = " + strconv.Quote(opts.WorkspaceDir) + "\n")
	}
	if opts.Principal != "" {
		b.WriteString("principal = " + strconv.Quote(opts.Principal) + "\n")
	}
	b.WriteString("\n[forge]\n")
	b.WriteString("kind = " + strconv.Quote(opts.ForgeKind) + "\n")
	b.WriteString("url = " + strconv.Quote(address) + "\n")
	b.WriteString("token = { file = " + strconv.Quote(tokenFile) + " }\n")
	if forge.CanWrite(opts.ForgeKind) {
		b.WriteString("# hold_label = \"hold\"\n")
	}
	b.WriteString("\n[[repositories]]\n")
	b.WriteString("alias = " + strconv.Quote(opts.Alias) + "\n")
	b.WriteString("repository = " + strconv.Quote(opts.Repository) + "\n")
	b.WriteString("# required_checks = [\"ci\"]\n")
	if forge.CanWrite(opts.ForgeKind) {
		b.WriteString("# secret_scan = \"off\"\n")
	}
	out := b.String()
	if _, err := parse([]byte(out)); err != nil {
		return "", err
	}
	return out, nil
}

// WriteStarter renders opts and writes a new 0600 configuration file at path.
// It fails closed without creating a file on invalid options, and never
// overwrites an existing file or follows a symlink at the target.
func WriteStarter(path string, opts InitOptions) error {
	if err := checkInitPath(path, "configuration file path"); err != nil {
		return err
	}
	dir, base := filepath.Dir(path), filepath.Base(path)
	if dir == path || base == "." || base == ".." {
		return errors.New("configuration file path must name a file in a directory")
	}
	content, err := StarterTemplate(opts)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return errors.New("the parent directory does not exist")
		}
		return errors.New("cannot open the parent directory")
	}
	defer root.Close()
	f, err := root.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return errors.New("configuration file already exists")
		}
		return errors.New("cannot create the configuration file")
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		root.Remove(base)
		return errors.New("cannot write the configuration file")
	}
	if err := f.Sync(); err != nil {
		f.Close()
		root.Remove(base)
		return errors.New("cannot sync the configuration file")
	}
	if err := f.Close(); err != nil {
		root.Remove(base)
		return errors.New("cannot close the configuration file")
	}
	return nil
}

func checkInitPath(path, name string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '"' }) {
		return errors.New(name + " must be a clean absolute path without control characters or quotes")
	}
	return nil
}
