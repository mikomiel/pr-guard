package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/secret"
)

const (
	head  = "version = 1\n[forge]\n"
	kind  = "kind = \"forgejo\"\n"
	at    = "url = \"https://forge.example\"\n"
	token = "token = { file = \"/synthetic/token\" }\n"
	entry = "[[repositories]]\nalias = \"sample\"\n"
	repo  = "repository = \"owner/name\"\n"
)

func TestForge(t *testing.T) {
	cfg, err := Load(write(t, head+kind+at+token+entry+repo+"required_checks = [\"CI / test (pull_request)\"]\n"+
		"[[repositories]]\nalias = \"other\"\nrepository = \"Owner_1/.name-2\"\n"))
	want := &Config{ArchiveLimit: 64 << 20, ArchiveAge: 30 * 24 * time.Hour, MaxPrograms: 16, MaxWaits: 8,
		Forge: &Forge{Kind: "forgejo", URL: "https://forge.example", Token: secret.Source{File: "/synthetic/token"}},
		Repositories: []Repository{
			{Alias: "sample", Repository: "owner/name", RequiredChecks: []string{"CI / test (pull_request)"},
				TargetBranch: "main", MaxWorkspaces: 20},
			{Alias: "other", Repository: "Owner_1/.name-2", TargetBranch: "main", MaxWorkspaces: 20},
		},
	}
	if err != nil || !reflect.DeepEqual(cfg, want) {
		t.Fatalf("%+v, %v", cfg, err)
	}
	for value, want := range map[string]secret.Source{
		`{ command = ["/synthetic/program"] }`:                          {Command: []string{"/synthetic/program"}, Limit: 10 * time.Second},
		`{ command = ["/synthetic/program", ""], timeout_seconds = 1 }`: {Command: []string{"/synthetic/program", ""}, Limit: time.Second},
		`{ command = ["/p", "a"], timeout_seconds = 30 }`:               {Command: []string{"/p", "a"}, Limit: 30 * time.Second},
	} {
		cfg, err := Load(write(t, head+kind+at+"token = "+value))
		if err != nil || !reflect.DeepEqual(cfg.Forge.Token, want) {
			t.Errorf("%s: %+v, %v", value, cfg, err)
		}
	}
	for _, address := range []string{"https://forge.example:8443/git/", "http://localhost:3000", "http://127.0.0.2", "http://[::1]:3000"} {
		if cfg, err := Load(write(t, head+kind+`url="`+address+`"`+"\n"+token)); err != nil || cfg.Forge.URL != address {
			t.Errorf("%s: %+v, %v", address, cfg, err)
		}
	}
	if cfg, err := Load(write(t, head+kind+at+token+entry+repo+"required_checks = "+checks(50))); err != nil || len(cfg.Repositories[0].RequiredChecks) != 50 {
		t.Errorf("50 checks: %+v, %v", cfg, err)
	}
}

func TestForgeGitHub(t *testing.T) {
	const gitHub = head + "kind = \"github\"\n"
	cfg, err := Load(write(t, gitHub+"url = \"https://github.com\"\n"+token+entry+repo))
	if err != nil || cfg.Forge.Kind != "github" || cfg.Repositories[0].Repository != "owner/name" {
		t.Fatalf("%+v, %v", cfg, err)
	}
	const refused = "key forge.url must be https://github.com; GitHub Enterprise Server is not supported"
	for _, content := range []string{gitHub + at + token, gitHub + "url = 1\n" + token} {
		if _, err := Load(write(t, content)); err == nil || err.Error() != refused {
			t.Errorf("%q: %v", content, err)
		}
	}
	if _, err := Load(write(t, gitHub+"url = \"https://github.com\"\n"+token+entry+"repository = \"o.o/name\"\n")); err == nil {
		t.Error("an owner with a dot")
	}
}

func TestForgeGitLab(t *testing.T) {
	const gitLab = head + "kind = \"gitlab\"\n"
	const glURL = "url = \"https://gitlab.example/sub/path\"\n"
	const nested = "repository = \"group/subgroup/project\"\n"
	cfg, err := Load(write(t, gitLab+glURL+token+entry+nested))
	if err != nil || cfg.Forge.Kind != "gitlab" || cfg.Forge.URL != "https://gitlab.example/sub/path" ||
		cfg.Repositories[0].Repository != "group/subgroup/project" {
		t.Fatalf("%+v, %v", cfg, err)
	}
	for name, tc := range map[string]struct{ content, want string }{
		"duplicate nested repo": {
			gitLab + glURL + token + entry + "repository = \"Group/Sub/Proj\"\n" +
				"[[repositories]]\nalias = \"two\"\nrepository = \"group/sub/proj\"\n",
			"key repository in entry 2 of repositories repeats an earlier repository",
		},
		"delete_landed_branch needs write_token": {
			gitLab + glURL + token + entry + nested + "delete_landed_branch = true\n",
			"key delete_landed_branch in entry 1 of repositories needs forge.write_token",
		},
	} {
		if cfg, err := Load(write(t, tc.content)); cfg != nil || err == nil || err.Error() != tc.want {
			t.Errorf("%s: %+v, %v", name, cfg, err)
		}
	}
	if cfg, err := Load(write(t, gitLab+glURL+token+"hold_label = \"hold\"\n")); err != nil || cfg.Forge.HoldLabel != "hold" {
		t.Errorf("hold_label: %+v, %v", cfg, err)
	}
	if cfg, err := Load(write(t, gitLab+glURL+token+"write_token = { file = \"/synthetic/write\" }\n"+entry+nested+"delete_landed_branch = true\n")); err != nil || !cfg.Repositories[0].DeleteLandedBranch {
		t.Errorf("delete_landed_branch: %+v, %v", cfg, err)
	}
}

// checks returns a TOML list of n different names.
func checks(n int) string {
	var names []string
	for i := range n {
		names = append(names, fmt.Sprintf("%q", fmt.Sprint("check ", i)))
	}
	return "[" + strings.Join(names, ",") + "]"
}

// "marker" stands for a value that must not appear in an error.
func TestForgeErrors(t *testing.T) {
	refused := func(content, want string) {
		t.Helper()
		cfg, err := Load(write(t, content))
		if cfg != nil || err == nil || err.Error() != want {
			t.Errorf("%q: %+v, %v", content, cfg, err)
		}
	}
	for content, want := range map[string]string{
		"version=1\nforge=\"marker\"":           "key forge must be a [forge] table",
		"version=1\n[[forge]]":                  "key forge must be a [forge] table",
		head:                                    "key forge.kind is missing",
		head + at + token:                       "key forge.kind is missing",
		head + kind + token:                     "key forge.url is missing",
		head + kind + at:                        "key forge.token is missing",
		head + "kind=\"marker\"\n" + at + token: `key forge.kind must be "forgejo", "github" or "gitlab"`,
		head + kind + at + token + "marker = 1": "unknown key marker in forge",

		"version=1\n" + entry + repo:                                                                           "key repository in entry 1 of repositories needs a [forge] table",
		"version=1\n" + entry + "required_checks=[\"a\"]":                                                      "key required_checks in entry 1 of repositories needs a [forge] table",
		head + kind + at + token + entry:                                                                       "key repository is missing in entry 1 of repositories",
		head + kind + at + token + entry + "repository=\"marker\"":                                             "key repository in entry 1 of repositories is not owner/name",
		head + kind + at + token + entry + "repository=7":                                                      "key repository in entry 1 of repositories is not owner/name",
		head + kind + at + token + entry + repo + "[[repositories]]\nalias=\"two\"\n" + repo:                   "key repository in entry 2 of repositories repeats an earlier repository",
		head + kind + at + token + entry + repo + "[[repositories]]\nalias=\"two\"\nrepository=\"Owner/NAME\"": "key repository in entry 2 of repositories repeats an earlier repository",
	} {
		refused(content, want)
	}
	for _, value := range []string{`7`, `""`, `"marker"`, `"forge.example"`, `"https://"`, `"https://:443"`, `"ssh://forge.example"`,
		`"http://forge.example"`, `"http://192.0.2.1"`, `"http://localhost.example"`, `"https://marker@forge.example"`,
		`"https://forge.example?marker"`, `"https://forge.example?"`, `"https://forge.example#marker"`, `"https://forge.example#"`,
		`"https://forge.example/%zz"`} {
		refused(head+kind+"url="+value+"\n"+token,
			"key forge.url must be an https URL without user, query or fragment; http is only for this computer")
	}
	const command = "key forge.token.command must be a list of arguments that starts with the absolute path of a program"
	const limit = "key forge.token.timeout_seconds must be a number from 1 to 30"
	const one = "key forge.token needs exactly one of file and command"
	const file = "key forge.token.file must be an absolute path"
	for value, want := range map[string]string{
		`"marker"`:                                     "key forge.token must be a table with file or command",
		`{}`:                                           one,
		`{ file = "/m", command = ["/m"] }`:            one,
		`{ file = "/m", marker = 1 }`:                  "unknown key marker in forge.token",
		`{ file = "/m", timeout_seconds = 5 }`:         "key forge.token.timeout_seconds needs command",
		`{ file = 7 }`:                                 file,
		`{ file = "marker" }`:                          file,
		`{ file = "/marker\u0000" }`:                   file,
		`{ command = "/marker" }`:                      command,
		`{ command = [] }`:                             command,
		`{ command = ["marker"] }`:                     command,
		`{ command = ["/m", 7] }`:                      command,
		`{ command = ["/m", "a\u0000"] }`:              command,
		`{ command = ["/m"], env = ["NAME"] }`:         "unknown key env in forge.token",
		`{ command = ["/m"], timeout_seconds = 0 }`:    limit,
		`{ command = ["/m"], timeout_seconds = 31 }`:   limit,
		`{ command = ["/m"], timeout_seconds = 1.5 }`:  limit,
		`{ command = ["/m"], timeout_seconds = "10" }`: limit,
	} {
		refused(head+kind+at+"token = "+value, want)
	}
	for _, value := range []string{`7`, `""`, `"marker"`, `"a/"`, `"/b"`, `"a/b/c"`, `"./b"`, `"a/.."`, `"a b/c"`, `"a/b?"`, `"a/ü"`} {
		refused(head+kind+at+token+entry+"repository="+value, "key repository in entry 1 of repositories is not owner/name")
	}
	for _, value := range []string{`"marker"`, `[]`, `[7]`, `[""]`, `[" marker"]`, `["marker "]`, `["marker\t"]`, `["\uFFFD"]`,
		`["a\u200B"]`, `["a\u001bb"]`, `["a\u202Eb"]`, `["` + strings.Repeat("a", 501) + `"]`,
		`["marker", "marker"]`, checks(51)} {
		refused(head+kind+at+token+entry+repo+"required_checks="+value,
			"key required_checks in entry 1 of repositories must be a list of 1 to 50 different check names without space at the start or end")
	}
}

func TestForgeWriteToken(t *testing.T) {
	cfg, err := Load(write(t, head+kind+at+token+"write_token = { file = \"/synthetic/write\" }"))
	if err != nil || !reflect.DeepEqual(cfg.Forge.WriteToken, &secret.Source{File: "/synthetic/write"}) {
		t.Fatalf("%+v, %v", cfg, err)
	}
	const same = "keys forge.token and forge.write_token must not name the same token"
	for _, test := range []struct{ read, write, want string }{
		{`{ file = "/synthetic/token" }`, `{ file = "/synthetic//token" }`, same},
		{`{ command = ["/p", "a"] }`, `{ command = ["/p", "a"], timeout_seconds = 1 }`, same},
		{`{ command = ["/p", "read"] }`, `{ command = ["/p", "write"] }`, ""},
		{`{ file = "/synthetic/token" }`, `"marker"`, "key forge.write_token must be a table with file or command"},
		{`{ file = "/synthetic/token" }`, `{ file = "marker" }`, "key forge.write_token.file must be an absolute path"},
		{`{ file = "/synthetic/token" }`, `{ marker = 1 }`, "unknown key marker in forge.write_token"},
	} {
		_, err := Load(write(t, head+kind+at+"token = "+test.read+"\nwrite_token = "+test.write))
		if got := fmt.Sprint(err); test.want == "" && err != nil || test.want != "" && got != test.want {
			t.Errorf("%s: %v", test.write, err)
		}
	}
}

func TestForgeHoldLabel(t *testing.T) {
	cfg, err := Load(write(t, head+kind+at+token+"hold_label = \"do not merge\""))
	if err != nil || cfg.Forge.HoldLabel != "do not merge" {
		t.Fatalf("%+v, %v", cfg, err)
	}
	for _, value := range []string{`""`, `" hold"`, `7`} {
		_, err := Load(write(t, head+kind+at+token+"hold_label = "+value))
		if err == nil || err.Error() != "key forge.hold_label must be a label name without space at the start or end" {
			t.Errorf("%s: %v", value, err)
		}
	}
	for _, value := range []string{`"%"`, `"a%2fb"`, `"."`, `".."`, `"a/./b"`, `"a/../b"`} {
		_, err := Load(write(t, head+kind+at+token+"hold_label = "+value))
		if err == nil || err.Error() != "key forge.hold_label must not contain % or a . or .. part" {
			t.Errorf("%s: %v", value, err)
		}
	}
	for _, value := range []string{".hold", "a..b", "scope/hold"} {
		cfg, err := Load(write(t, head+kind+at+token+fmt.Sprintf("hold_label = %q", value)))
		if err != nil || cfg.Forge.HoldLabel != value {
			t.Errorf("%q: %+v, %v", value, cfg, err)
		}
	}
	github := head + "kind = \"github\"\nurl = \"https://github.com\"\n" + token + "hold_label = \"hold\""
	if cfg, err := Load(write(t, github)); err != nil || cfg.Forge.HoldLabel != "hold" {
		t.Errorf("github: %+v, %v", cfg, err)
	}
}

func TestDeleteLandedBranch(t *testing.T) {
	const key, writes = "delete_landed_branch = ", "write_token = { file = \"/synthetic/write\" }\n"
	const github = "kind = \"github\"\nurl = \"https://github.com\"\n"
	for _, test := range []struct{ file, want string }{
		{head + kind + at + token + entry + repo + key + "false", ""},
		{head + kind + at + token + writes + entry + repo + key + "true", ""},
		{head + kind + at + token + writes + entry + repo + key + "1", "must be true or false"},
		{head + kind + at + token + entry + repo + key + "true", "needs forge.write_token"},
		{head + github + token + writes + entry + repo + key + "true", ""},
		{head + github + token + entry + repo + key + "true", "needs forge.write_token"},
		{"version = 1\n" + entry + key + "true", "needs a [forge] table"},
	} {
		cfg, err := Load(write(t, test.file))
		if test.want == "" && (err != nil || cfg.Repositories[0].DeleteLandedBranch != strings.HasSuffix(test.file, "true")) ||
			test.want != "" && (err == nil || err.Error() != "key delete_landed_branch in entry 1 of repositories "+test.want) {
			t.Errorf("%s: %+v, %v", test.file, cfg, err)
		}
	}
}
