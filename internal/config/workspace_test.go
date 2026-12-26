package config

import (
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
