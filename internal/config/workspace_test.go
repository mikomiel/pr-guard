package config

import (
	"reflect"
	"strconv"
	"testing"
)

func TestWorkspaceKeys(t *testing.T) {
	cfg, err := Load(write(t, "version = 1\nstate_dir = \"/synthetic/state\"\nworkspace_dir = \"/synthetic/state-work\"\n"+
		"principal = \"agent-1\"\n[forge]\n"+kind+at+token+entry+repo+"target_branch = \"release/1.x\"\nmax_workspaces = 1000\n"))
	if err != nil || cfg.WorkspaceDir != "/synthetic/state-work" || cfg.Principal != "agent-1" ||
		cfg.Repositories[0].TargetBranch != "release/1.x" || cfg.Repositories[0].MaxWorkspaces != 1000 {
		t.Fatalf("%+v, %v", cfg, err)
	}
	refused := func(content, want string) {
		t.Helper()
		if cfg, err := Load(write(t, content)); cfg != nil || err == nil || err.Error() != want {
			t.Errorf("%q: %+v, %v", content, cfg, err)
		}
	}
	const state = "version = 1\nstate_dir = \"/synthetic/state\"\nworkspace_dir = "
	for _, dir := range []string{"/synthetic/state", "/synthetic/state/work", "/synthetic", "/"} {
		refused(state+strconv.Quote(dir), "key workspace_dir must not be equal to, inside or around state_dir")
	}
	for _, value := range []string{`7`, `""`, `"marker"`, `"/a/"`, `"/a/../b"`, `"/a\u0000"`} {
		refused("version = 1\nworkspace_dir = "+value,
			"key workspace_dir must be an absolute path without . or .. parts and without a trailing separator")
	}
	for _, value := range []string{`7`, `""`, `"Marker"`, `"a.b"`, `"a b"`} {
		refused("version = 1\nprincipal = "+value, "key principal must have the form of a repository alias")
	}
	for _, key := range []string{"target_branch", "max_workspaces"} {
		refused("version = 1\n"+entry+key+" = 1", "key "+key+" in entry 1 of repositories needs a [forge] table")
	}
	for _, value := range []string{`0`, `1001`, `-1`, `1.5`, `"3"`} {
		refused(head+kind+at+token+entry+repo+"max_workspaces = "+value,
			"key max_workspaces in entry 1 of repositories must be a number from 1 to 1000")
	}
	for _, value := range []string{`7`, `"-a"`} {
		refused(head+kind+at+token+entry+repo+"target_branch = "+value,
			"key target_branch in entry 1 of repositories is not a Git branch name")
	}
}

func TestPerRepositoryWorkspaceDir(t *testing.T) {
	// Valid without [forge] and without top-level workspace_dir.
	cfg, err := Load(write(t, "version = 1\nstate_dir = \"/synthetic/state\"\nprincipal = \"agent\"\n"+
		"[[repositories]]\nalias = \"alpha\"\nworkspace_dir = \"/synthetic/work\"\n"+
		"[[repositories]]\nalias = \"beta\"\nworkspace_dir = \"/synthetic/work-2\"\n"+
		"[[repositories]]\nalias = \"shared\"\nworkspace_dir = \"/synthetic/work\"\n"))
	if err != nil {
		t.Fatalf("without forge: %v", err)
	}
	if !cfg.HasWorkspaceDir() || cfg.WorkspaceDirFor("alpha") != "/synthetic/work" ||
		cfg.WorkspaceDirFor("beta") != "/synthetic/work-2" || cfg.WorkspaceDirFor("other") != "" {
		t.Fatalf("unexpected lookup: %+v", cfg)
	}
	wantDirs := map[string]string{"alpha": "/synthetic/work", "beta": "/synthetic/work-2", "shared": "/synthetic/work"}
	if !reflect.DeepEqual(cfg.WorkspaceDirs(), wantDirs) {
		t.Fatalf("WorkspaceDirs=%v, want %v", cfg.WorkspaceDirs(), wantDirs)
	}

	// Mix of top-level default, override, repo matching top-level, and inherited default.
	cfg, err = Load(write(t, "version = 1\nstate_dir = \"/synthetic/state\"\nworkspace_dir = \"/synthetic/def\"\n"+
		"principal = \"agent\"\n[forge]\n"+kind+at+token+
		"[[repositories]]\nalias = \"alpha\"\nrepository = \"owner/alpha\"\nworkspace_dir = \"/synthetic/a\"\n"+
		"[[repositories]]\nalias = \"same\"\nrepository = \"owner/same\"\nworkspace_dir = \"/synthetic/def\"\n"+
		"[[repositories]]\nalias = \"inherit\"\nrepository = \"owner/inherit\"\n"))
	if err != nil {
		t.Fatalf("mixed: %v", err)
	}
	if !cfg.HasWorkspaceDir() || cfg.WorkspaceDirFor("alpha") != "/synthetic/a" ||
		cfg.WorkspaceDirFor("same") != "/synthetic/def" || cfg.WorkspaceDirFor("inherit") != "/synthetic/def" ||
		cfg.WorkspaceDirFor("missing") != "/synthetic/def" {
		t.Fatalf("unexpected mixed lookup: %+v", cfg)
	}
	wantMixed := map[string]string{"alpha": "/synthetic/a", "same": "/synthetic/def"}
	if !reflect.DeepEqual(cfg.WorkspaceDirs(), wantMixed) {
		t.Fatalf("WorkspaceDirs=%v, want %v", cfg.WorkspaceDirs(), wantMixed)
	}

	// Config with no workspace_dir at all.
	cfg, err = Load(write(t, "version = 1\nstate_dir = \"/synthetic/state\"\n"))
	if err != nil || cfg.HasWorkspaceDir() || cfg.WorkspaceDirs() != nil || cfg.WorkspaceDirFor("alpha") != "" {
		t.Fatalf("empty workspace dirs: %+v, %v", cfg, err)
	}

	refused := func(content, want string) {
		t.Helper()
		if cfg, err := Load(write(t, content)); cfg != nil || err == nil || err.Error() != want {
			t.Errorf("%q: %+v, %v (want %q)", content, cfg, err, want)
		}
	}
	const repoBase = "version = 1\nstate_dir = \"/synthetic/state\"\n[[repositories]]\nalias = \"alpha\"\nworkspace_dir = "
	for _, value := range []string{`7`, `""`, `"rel"`, `"/a/"`, `"/a/../b"`, `"/a\u0000"`} {
		refused(repoBase+value,
			"key workspace_dir in entry 1 of repositories must be an absolute path without . or .. parts and without a trailing separator")
	}
	for _, dir := range []string{"/synthetic/state", "/synthetic/state/work", "/synthetic", "/"} {
		refused(repoBase+strconv.Quote(dir),
			"key workspace_dir in entry 1 of repositories must not be equal to, inside or around state_dir")
	}
	const withTop = "version = 1\nworkspace_dir = \"/synthetic/work\"\n[[repositories]]\nalias = \"alpha\"\nworkspace_dir = "
	for _, dir := range []string{"/synthetic/work/sub", "/synthetic", "/"} {
		refused(withTop+strconv.Quote(dir),
			"key workspace_dir in entry 1 of repositories must not be inside or around workspace_dir")
	}
	const withEarlier = "version = 1\n" +
		"[[repositories]]\nalias = \"alpha\"\nworkspace_dir = \"/synthetic/a\"\n" +
		"[[repositories]]\nalias = \"beta\"\nworkspace_dir = "
	for _, dir := range []string{"/synthetic/a/b", "/synthetic"} {
		refused(withEarlier+strconv.Quote(dir),
			"key workspace_dir in entry 2 of repositories must not be inside or around another repository's workspace_dir")
	}
}
