package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "synthetic-marker")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	const one = "version = 1\n[[repositories]]\nalias = \"alpha\"\n"
	for content, want := range map[string][]Repository{
		"version = 1":                                  nil,
		"version=1\nrepositories=[]":                   nil,
		one + "[[repositories]]\nalias = \"beta-2\"\n": {{Alias: "alpha"}, {Alias: "beta-2"}},
		one + strings.Repeat("#", maxSize-len(one)):    {{Alias: "alpha"}},
	} {
		cfg, err := Load(write(t, content))
		if err != nil || !reflect.DeepEqual(cfg.Repositories, want) {
			t.Errorf("%.80q: %+v, %v", content, cfg, err)
		}
	}
	// "marker" stands for a value or a key that must not appear in an error.
	for content, want := range map[string]string{
		"":                                "key version is missing",
		"Version = 1":                     "key version is missing",
		"version = 2\nmarker9 = 1":        "key version must be the number 1",
		`version = "marker"`:              "key version must be the number 1",
		"version = 1.0":                   "key version must be the number 1",
		"version=1\nstate-dir=\"marker\"": "unknown key state-dir",
		"version=1\nVersion=2":            "unknown key, not shown because of its form",
		"version=1\nmarker9=1":            "unknown key, not shown because of its form",
		"version=1\n[marker]":             "unknown key marker", // A plain name is shown.
		one + "token = \"marker\"":        "unknown key token in entry 1 of repositories",
		one + "Alias = \"marker\"":        "unknown key in entry 1 of repositories, not shown because of its form",
		`version=1` + "\n" + `repositories="marker"`:    "key repositories must be a list of [[repositories]] tables",
		`version=1` + "\n" + `repositories=["marker"]`:  "key repositories must be a list of [[repositories]] tables",
		"version=1\n[repositories]\nalias=\"marker\"":   "key repositories must be a list of [[repositories]] tables",
		"version=1\n[[repositories]]":                   "key alias is missing in entry 1 of repositories",
		"version=1\n[[repositories]]\nalias=7":          "key alias in entry 1 of repositories is not a repository alias",
		"version=1\n[[repositories]]\nalias=\"Marker\"": "key alias in entry 1 of repositories is not a repository alias",
		one + "[[repositories]]\nalias=\"alpha\"":       "key alias in entry 2 of repositories repeats an earlier alias",
		"version=1\nversion=1":                          "line 2, key version: defined more than once",
		one + "alias=\"marker\"":                        "line 4, key alias: defined more than once",
		"version=1\nrepositories=[]\n[[repositories]]":  "line 3, key repositories: defined more than once",
		"version=1\nmarker9=1\nmarker9=2":               "line 3: defined more than once",
		"version=1\n[a.b.c.d]\n[a.b.c.d]":               "line 3, key a.b.c.d: defined more than once",
		"version=1\n[a.b.c.d.e]\n[a.b.c.d.e]":           "line 3: defined more than once",
		"version=1\nmarker":                             "line 2: the file is not valid TOML",
		"version=1\nx=marker":                           "line 2: the file is not valid TOML",
		"version=1\nx=\"marker":                         "line 2: the file is not valid TOML",
		one + strings.Repeat("#", maxSize-len(one)+1):   "the configuration file is larger than 64 KiB",
	} {
		cfg, err := Load(write(t, content))
		if cfg != nil || err == nil || err.Error() != want {
			t.Errorf("%.80q: %+v, %v", content, cfg, err)
		}
	}
	cfg, err := Load(write(t, "version=1\nstate_dir=\"/synthetic/state\""))
	if err != nil || cfg.StateDir != "/synthetic/state" {
		t.Errorf("state_dir: %+v, %v", cfg, err)
	}
	for content, want := range map[string]Config{
		"version=1": {ArchiveLimit: 64 << 20, ArchiveAge: 30 * 24 * time.Hour, MaxPrograms: 16, MaxWaits: 8},
		"version=1\narchive_limit_mb=1024\narchive_days=1": {ArchiveLimit: 1 << 30, ArchiveAge: 24 * time.Hour, MaxPrograms: 16, MaxWaits: 8},
		"version=1\nmax_programs=32\nmax_waits=12":         {ArchiveLimit: 64 << 20, ArchiveAge: 30 * 24 * time.Hour, MaxPrograms: 32, MaxWaits: 12},
		"version=1\nmax_programs=2\nmax_waits=1":           {ArchiveLimit: 64 << 20, ArchiveAge: 30 * 24 * time.Hour, MaxPrograms: 2, MaxWaits: 1},
		"version=1\nmax_programs=128\nmax_waits=127":       {ArchiveLimit: 64 << 20, ArchiveAge: 30 * 24 * time.Hour, MaxPrograms: 128, MaxWaits: 127},
	} {
		cfg, err := Load(write(t, content))
		if err != nil || cfg.ArchiveLimit != want.ArchiveLimit || cfg.ArchiveAge != want.ArchiveAge ||
			cfg.MaxPrograms != want.MaxPrograms || cfg.MaxWaits != want.MaxWaits {
			t.Errorf("%s: %+v, %v", content, cfg, err)
		}
	}
	for content, want := range map[string]string{
		"archive_limit_mb=0":            "key archive_limit_mb must be a number from 1 to 1024",
		"archive_limit_mb=1025":         "key archive_limit_mb must be a number from 1 to 1024",
		`archive_days="marker"`:         "key archive_days must be a number from 1 to 3650",
		"archive_days=3651":             "key archive_days must be a number from 1 to 3650",
		"max_programs=1":                "key max_programs must be a number from 2 to 128",
		"max_programs=129":              "key max_programs must be a number from 2 to 128",
		`max_programs="marker"`:         "key max_programs must be a number from 2 to 128",
		"max_waits=0":                   "key max_waits must be a number from 1 to 127",
		"max_waits=128":                 "key max_waits must be a number from 1 to 127",
		`max_waits="marker"`:            "key max_waits must be a number from 1 to 127",
		"max_programs=8":                "key max_waits must be less than max_programs",
		"max_waits=16":                  "key max_waits must be less than max_programs",
		"max_programs=10\nmax_waits=10": "key max_waits must be less than max_programs",
		"max_programs=10\nmax_waits=12": "key max_waits must be less than max_programs",
	} {
		cfg, err := Load(write(t, "version=1\n"+content))
		if cfg != nil || err == nil || err.Error() != want {
			t.Errorf("%s: %+v, %v", content, cfg, err)
		}
	}
	for _, value := range []string{`7`, `""`, `"marker"`, `"~/marker"`, `"/marker/"`, `"/a/../marker"`, `"/marker\u0000"`} {
		cfg, err := Load(write(t, "version=1\nstate_dir="+value))
		if cfg != nil || err == nil || err.Error() != "key state_dir must be an absolute path without . or .. parts and without a trailing separator" {
			t.Errorf("%s: %+v, %v", value, cfg, err)
		}
	}
	dir := t.TempDir()
	for path, want := range map[string]string{
		dir:                                    "the configuration file is not a regular file",
		filepath.Join(dir, "synthetic-marker"): "the configuration file does not exist",
	} {
		// Windows cannot open a directory in the same way.
		if _, err := Load(path); err == nil || os.PathSeparator == '/' && err.Error() != want {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// Git itself says which names are branches.
func TestBranchNames(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	for _, name := range []string{"main", "a/b", "a-b", "a.b", "a@b", "a{b", "a\u00a0b", "ü", "HEADS", "a/HEAD", "a.lockx",
		"", "@", "HEAD", "-a", "a.", "a..b", "a@{b", "a b", "a\tb", "a\x7f", "a~b", "a^b", "a:b", "a?b", "a*b", "a[b", "a\\b",
		"/a", "a/", "a//b", ".a", "a/.b", "a.lock", "a.lock/b"} {
		cmd := exec.Command(git, "check-ref-format", "--branch", name)
		cmd.Dir = t.TempDir() // Outside a repository, "@{-1}" means nothing.
		if want := cmd.Run() == nil; IsBranch(name) != want {
			t.Errorf("IsBranch(%q) = %t", name, !want)
		}
	}
}
