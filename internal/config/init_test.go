package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStarterTemplateAndWrite(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	workDir := filepath.Join(dir, "work")
	tokenFile := filepath.Join(dir, "token")

	t.Run("forgejo minimal round trip", func(t *testing.T) {
		path := filepath.Join(dir, "forgejo-min.toml")
		opts := InitOptions{
			ForgeKind:  "forgejo",
			ForgeURL:   "https://forge.example",
			Alias:      "sample",
			Repository: "owner/repo",
		}
		if err := WriteStarter(path, opts); err != nil {
			t.Fatalf("WriteStarter: %v", err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0o600 {
				t.Errorf("mode = %o, want 0600", mode)
			}
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "# hold_label = \"hold\"") {
			t.Errorf("missing Forgejo hold_label comment:\n%s", raw)
		}
		if !strings.Contains(string(raw), "# secret_scan = \"off\"") {
			t.Errorf("missing Forgejo secret_scan comment:\n%s", raw)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Forge == nil || cfg.Forge.Kind != "forgejo" || cfg.Forge.Token.File != defaultStarterTokenFile ||
			len(cfg.Repositories) != 1 || cfg.Repositories[0].Alias != "sample" || cfg.Repositories[0].Repository != "owner/repo" {
			t.Fatalf("unexpected cfg: %+v", cfg)
		}
	})

	t.Run("forgejo full round trip", func(t *testing.T) {
		path := filepath.Join(dir, "forgejo-full.toml")
		opts := InitOptions{
			ForgeKind:    "forgejo",
			ForgeURL:     "https://forge.example",
			Alias:        "sample",
			Repository:   "owner/repo",
			TokenFile:    tokenFile,
			StateDir:     stateDir,
			WorkspaceDir: workDir,
			Principal:    "agent-one",
		}
		if err := WriteStarter(path, opts); err != nil {
			t.Fatalf("WriteStarter: %v", err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.StateDir != stateDir || cfg.WorkspaceDir != workDir || cfg.Principal != "agent-one" ||
			cfg.Forge.Token.File != tokenFile {
			t.Fatalf("unexpected cfg: %+v", cfg)
		}
	})

	t.Run("github default url round trip", func(t *testing.T) {
		path := filepath.Join(dir, "github.toml")
		opts := InitOptions{
			ForgeKind:  "github",
			Alias:      "gh-sample",
			Repository: "owner/repo",
		}
		if err := WriteStarter(path, opts); err != nil {
			t.Fatalf("WriteStarter: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "# hold_label = \"hold\"") {
			t.Errorf("missing GitHub hold_label comment:\n%s", raw)
		}
		if !strings.Contains(string(raw), "# secret_scan = \"off\"") {
			t.Errorf("missing GitHub secret_scan comment:\n%s", raw)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Forge == nil || cfg.Forge.Kind != "github" || cfg.Forge.URL != "https://github.com" {
			t.Fatalf("unexpected cfg: %+v", cfg)
		}
	})

	t.Run("gitlab minimal round trip", func(t *testing.T) {
		path := filepath.Join(dir, "gitlab-min.toml")
		opts := InitOptions{
			ForgeKind:  "gitlab",
			ForgeURL:   "https://gitlab.example",
			Alias:      "gl-app",
			Repository: "group/subgroup/project",
		}
		if err := WriteStarter(path, opts); err != nil {
			t.Fatalf("WriteStarter: %v", err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0o600 {
				t.Errorf("mode = %o, want 0600", mode)
			}
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "# hold_label = \"hold\"") {
			t.Errorf("missing GitLab hold_label comment:\n%s", raw)
		}
		if !strings.Contains(string(raw), "# secret_scan = \"off\"") {
			t.Errorf("missing GitLab secret_scan comment:\n%s", raw)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Forge == nil || cfg.Forge.Kind != "gitlab" || cfg.Forge.URL != "https://gitlab.example" ||
			len(cfg.Repositories) != 1 || cfg.Repositories[0].Alias != "gl-app" ||
			cfg.Repositories[0].Repository != "group/subgroup/project" {
			t.Fatalf("unexpected cfg: %+v", cfg)
		}
	})

	t.Run("refuses overwrite and symlink target", func(t *testing.T) {
		existing := filepath.Join(dir, "existing.toml")
		if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		opts := InitOptions{ForgeKind: "github", Alias: "sample", Repository: "owner/repo"}
		if err := WriteStarter(existing, opts); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("overwrite: got %v, want already exists", err)
		}
		got, err := os.ReadFile(existing)
		if err != nil || string(got) != "keep" {
			t.Errorf("existing file modified: %q, %v", got, err)
		}
		if runtime.GOOS != "windows" {
			link := filepath.Join(dir, "link.toml")
			target := filepath.Join(dir, "absent.toml")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := WriteStarter(link, opts); err == nil || !strings.Contains(err.Error(), "already exists") {
				t.Errorf("symlink: got %v, want already exists", err)
			}
			if _, err := os.Lstat(target); !os.IsNotExist(err) {
				t.Errorf("symlink target created: %v", err)
			}
		}
	})

	t.Run("rejects invalid inputs without creating file", func(t *testing.T) {
		base := InitOptions{ForgeKind: "forgejo", ForgeURL: "https://forge.example", Alias: "sample", Repository: "owner/repo"}
		bad := map[string]struct {
			path string
			opts InitOptions
		}{
			"relative path":    {"rel.toml", base},
			"missing parent":   {filepath.Join(dir, "missing", "cfg.toml"), base},
			"bad kind":         {filepath.Join(dir, "bad-kind.toml"), InitOptions{ForgeKind: "gitea", ForgeURL: base.ForgeURL, Alias: base.Alias, Repository: base.Repository}},
			"bad url":          {filepath.Join(dir, "bad-url.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: "http://forge.example", Alias: base.Alias, Repository: base.Repository}},
			"bad alias":        {filepath.Join(dir, "bad-alias.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: base.ForgeURL, Alias: "BAD/alias", Repository: base.Repository}},
			"bad repo":         {filepath.Join(dir, "bad-repo.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: base.ForgeURL, Alias: base.Alias, Repository: "owner"}},
			"overlapping dirs": {filepath.Join(dir, "overlap.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: base.ForgeURL, Alias: base.Alias, Repository: base.Repository, StateDir: dir, WorkspaceDir: workDir}},
			"token newline":    {filepath.Join(dir, "tok-nl.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: base.ForgeURL, Alias: base.Alias, Repository: base.Repository, TokenFile: tokenFile + "\n[x]"}},
			"token quote":      {filepath.Join(dir, "tok-q.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: base.ForgeURL, Alias: base.Alias, Repository: base.Repository, TokenFile: tokenFile + "\"x"}},
			"token nul":        {filepath.Join(dir, "tok-nul.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: base.ForgeURL, Alias: base.Alias, Repository: base.Repository, TokenFile: tokenFile + "\x00"}},
			"bad principal":    {filepath.Join(dir, "bad-prin.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: base.ForgeURL, Alias: base.Alias, Repository: base.Repository, Principal: "bad\n\"name\""}},
			"url injection":    {filepath.Join(dir, "url-inj.toml"), InitOptions{ForgeKind: "forgejo", ForgeURL: "https://forge.example\"\n[other]", Alias: base.Alias, Repository: base.Repository}},
		}
		for name, tc := range bad {
			if err := WriteStarter(tc.path, tc.opts); err == nil {
				t.Errorf("%s: expected error", name)
			}
			if filepath.IsAbs(tc.path) {
				if _, err := os.Lstat(tc.path); !os.IsNotExist(err) {
					t.Errorf("%s: file should not exist: %v", name, err)
				}
			}
		}
	})
}
