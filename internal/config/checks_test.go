package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const withForge = "version=1\n[forge]\nkind=\"forgejo\"\nurl=\"https://forge.example\"\ntoken={file=\"/synthetic/token\"}\n"

func TestChecks(t *testing.T) {
	// Absolute on every system that runs the test, and written as TOML text.
	program := filepath.Join(t.TempDir(), "synthetic-marker")
	quoted := `'` + program + `'`
	command := `command=[` + quoted + `,"-x"]`
	check := func(name, rest string) string {
		return "[[checks]]\nname=\"" + name + "\"\n" + command + "\n" + rest + "\n"
	}
	repository := func(rest string) string {
		return "[[repositories]]\nalias=\"a\"\nrepository=\"o/n\"\n" + rest + "\n"
	}
	two := check("secrets", "") + check("rules", "timeout_seconds=30") + check("unused", "timeout_seconds=31")

	// The programs do not exist, as for a token command, and "unused" is accepted.
	cfg, err := Load(write(t, withForge+two+repository("checks=[\"rules\",\"secrets\"]\nsecret_scan=\"rules\"")))
	if err != nil {
		t.Fatal(err)
	}
	args := []string{program, "-x"}
	want := []Check{{"secrets", args, 30 * time.Second}, {"rules", args, 30 * time.Second}, {"unused", args, 31 * time.Second}}
	if !reflect.DeepEqual(cfg.Checks, want) {
		t.Errorf("%+v", cfg.Checks)
	}
	if r := cfg.Repositories[0]; !reflect.DeepEqual(r.Checks, []string{"rules", "secrets"}) || r.SecretScan != "rules" {
		t.Errorf("%+v", r)
	}

	for rest, scan := range map[string]string{
		"":                               "",
		"checks=[]\nsecret_scan=\"off\"": "off",
		`checks=["secrets"]`:             "",
		"checks=[\"secrets\"]\nsecret_scan=\"off\"": "off",
	} {
		cfg, err := Load(write(t, withForge+two+repository(rest)))
		if err != nil || cfg.Repositories[0].SecretScan != scan {
			t.Errorf("%s: %+v, %v", rest, cfg, err)
		}
	}

	// 180 seconds: each check once and the scan twice.
	full := check("scan", "") + check("other", "timeout_seconds=120") + repository("checks=[\"scan\",\"other\"]\nsecret_scan=\"scan\"")
	if _, err := Load(write(t, withForge+full)); err != nil {
		t.Errorf("the whole time of the checks: %v", err)
	}

	const (
		name    = `key name in entry 1 of checks must be a check name of 1 to 100 printable characters, without space at the start or end, and not "off"`
		absent  = "key command in entry 1 of checks must be a list of arguments that starts with the absolute path of a program"
		timeout = "key timeout_seconds in entry 1 of checks must be a number from 1 to 180"
		names   = "key checks in entry 1 of repositories must be a list of different names from [[checks]]"
		scan    = `key secret_scan in entry 1 of repositories must be "off" or one of the names in checks of this entry`
		tooLong = "key checks in entry 1 of repositories: one publication can run each check once and secret_scan twice; " +
			"counted so, the time limits add up to more than 180 seconds"
	)
	for content, want := range map[string]string{
		check("a", "fast=true"):                                             "unknown key fast in entry 1 of checks",
		check("a", `env=["MARKER"]`):                                        "unknown key env in entry 1 of checks",
		"[[checks]]\n" + command:                                            "key name is missing in entry 1 of checks",
		"[[checks]]\nname=\"a\"":                                            "key command is missing in entry 1 of checks",
		"[[checks]]\nname=7\n" + command:                                    name,
		check("", ""):                                                       name,
		check(" marker", ""):                                                name,
		check("off", ""):                                                    name,
		check(`a\u001b[2Jb`, ""):                                            name,
		check(`a\nb`, ""):                                                   name,
		check(`a\u2028b`, ""):                                               name,
		check(strings.Repeat("n", 101), ""):                                 name,
		check("a", "") + check("a", ""):                                     "key name in entry 2 of checks repeats an earlier name",
		"[[checks]]\nname=\"a\"\ncommand=\"m\"":                             absent,
		"[[checks]]\nname=\"a\"\ncommand=[]":                                absent,
		"[[checks]]\nname=\"a\"\ncommand=[\"m\"]":                           absent,
		"[[checks]]\nname=\"a\"\ncommand=[" + quoted + ",\"\\u0000\"]":      absent,
		check("a", "timeout_seconds=0"):                                     timeout,
		check("a", "timeout_seconds=181"):                                   timeout,
		check("a", `timeout_seconds="marker"`):                              timeout,
		two + repository(`checks="secrets"`):                                names,
		two + repository(`checks=["marker"]`):                               names,
		two + repository(`checks=["rules","rules"]`):                        names,
		two + repository(`secret_scan="secrets"`):                           scan,
		two + repository("checks=[\"rules\"]\nrequired_checks=[\"rules\"]"): "key checks in entry 1 of repositories and required_checks must not have the same name",
		two + repository("checks=[\"rules\"]\nsecret_scan=\"secrets\""):     scan,
		two + repository(`secret_scan="Off"`):                               scan,
		two + repository("secret_scan=true"):                                scan,
		// 181 seconds without a scan (60+60+61), and 181 with the scan counted twice (2*31+119).
		check("c1", "timeout_seconds=60") + check("c2", "timeout_seconds=60") + check("c3", "timeout_seconds=61") +
			repository("checks=[\"c1\",\"c2\",\"c3\"]\nsecret_scan=\"off\""): tooLong,
		check("scan", "timeout_seconds=31") + check("other", "timeout_seconds=119") +
			repository("checks=[\"scan\",\"other\"]\nsecret_scan=\"scan\""): tooLong,
	} {
		cfg, err := Load(write(t, withForge+content))
		if cfg != nil || err == nil || err.Error() != want {
			t.Errorf("%q: %+v, %v", content, cfg, err)
		}
	}
	if _, err := Load(write(t, withForge+check(strings.Repeat("ń", 100), ""))); err != nil {
		t.Errorf("a name of 100 characters: %v", err)
	}
	// Before [forge], so that the key is not in that table.
	for _, value := range []string{`"marker"`, `["marker"]`} {
		_, err := Load(write(t, "version=1\nchecks="+value))
		if err == nil || err.Error() != "key checks must be a list of [[checks]] tables" {
			t.Errorf("%s: %v", value, err)
		}
	}
	for _, key := range []string{"checks=[]", `secret_scan="off"`} {
		_, err := Load(write(t, "version=1\n[[repositories]]\nalias=\"a\"\n"+key))
		name, _, _ := strings.Cut(key, "=")
		if err == nil || err.Error() != "key "+name+" in entry 1 of repositories needs a [forge] table" {
			t.Errorf("%s: %v", key, err)
		}
	}
}

func TestWaiting(t *testing.T) {
	const entry = "[[repositories]]\nalias=\"a\"\nrepository=\"o/n\"\n"
	cfg, err := Load(write(t, withForge+entry+"waiting_checks=[\"queue\"]\nstart_limit_seconds=604800"))
	if err != nil {
		t.Fatal(err)
	}
	if r := cfg.Repositories[0]; !reflect.DeepEqual(r.WaitingChecks, []string{"queue"}) || r.StartLimit != 7*24*time.Hour {
		t.Errorf("%+v", r)
	}
	const (
		names = "key waiting_checks in entry 1 of repositories must be a list of 1 to 50 different check names without space at the start or end"
		limit = "key start_limit_seconds in entry 1 of repositories must be a number from 1 to 604800"
	)
	for line, want := range map[string]string{
		`waiting_checks="marker"`:      names,
		`waiting_checks=[]`:            names,
		`waiting_checks=["a","a"]`:     names,
		`start_limit_seconds=0`:        limit,
		`start_limit_seconds=604801`:   limit,
		`start_limit_seconds="marker"`: limit,
	} {
		if cfg, err := Load(write(t, withForge+entry+line)); cfg != nil || err == nil || err.Error() != want {
			t.Errorf("%s: %+v, %v", line, cfg, err)
		}
	}
	for _, line := range []string{`waiting_checks=["a"]`, `start_limit_seconds=1`} {
		_, err := Load(write(t, "version=1\n[[repositories]]\nalias=\"a\"\n"+line))
		name, _, _ := strings.Cut(line, "=")
		if err == nil || err.Error() != "key "+name+" in entry 1 of repositories needs a [forge] table" {
			t.Errorf("%s: %v", line, err)
		}
	}
}

func TestRecreatable(t *testing.T) {
	const entry = "[[repositories]]\nalias=\"a\"\nrepository=\"o/n\"\nrecreatable="
	long := strings.Repeat("x", 255)
	cfg, err := Load(write(t, withForge+entry+`["node_modules", ".venv", "build/out", "a b", "`+long+`"]`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Repositories[0].Recreatable; !reflect.DeepEqual(got, []string{"node_modules", ".venv", "build/out", "a b", long}) {
		t.Errorf("%q", got)
	}
	many := make([]string, 51)
	for i := range many {
		many[i] = fmt.Sprintf("%q", fmt.Sprint(i))
	}
	if _, err := Load(write(t, withForge+entry+"["+strings.Join(many[:50], ",")+"]")); err != nil {
		t.Error("50 entries:", err)
	}
	const want = "key recreatable in entry 1 of repositories must be a list of 1 to 50 different names or relative paths " +
		"of at most 255 bytes, without wildcards, backslashes, control characters, a / at the start or end, or a . or .. or .git part"
	for _, value := range []string{`"marker"`, `[1]`, `[]`, `[""]`, `["/a"]`, `["a/"]`, `["a//b"]`, `["."]`, `["./a"]`, `["a/../b"]`,
		`[".git"]`, `["a/.GIT/b"]`, `["a*"]`, `["a?"]`, `["[a]"]`, `["a\\b"]`, `["a\nb"]`, `["a\u007fb"]`, `["a","b","a"]`,
		`["` + long + `x"]`, "[" + strings.Join(many, ",") + "]"} {
		if cfg, err := Load(write(t, withForge+entry+value)); cfg != nil || err == nil || err.Error() != want {
			t.Errorf("%s: %+v, %v", value, cfg, err)
		}
	}
	_, err = Load(write(t, "version=1\n[[repositories]]\nalias=\"a\"\nrecreatable=[\"a\"]"))
	if err == nil || err.Error() != "key recreatable in entry 1 of repositories needs a [forge] table" {
		t.Error(err)
	}
}
