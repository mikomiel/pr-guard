package config

import (
	"path/filepath"
	"testing"
)

func TestText(t *testing.T) {
	command := `command=['` + filepath.Join(t.TempDir(), "synthetic-marker") + `']`
	check := func(name, seconds string) string {
		return "[[checks]]\nname=\"" + name + "\"\n" + command + "\ntimeout_seconds=" + seconds + "\n"
	}
	load := func(checks, rest string) (*Config, error) {
		return Load(write(t, withForge+checks+"[[repositories]]\nalias=\"a\"\nrepository=\"o/n\"\n"+rest))
	}
	const scan = "checks=[\"scan\"]\nsecret_scan=\"scan\"\ntext=\"writer\""
	// Three scans of 40 and two runs of 30 are the 180 seconds.
	cfg, err := load(check("scan", "40")+check("writer", "30"), scan)
	if err != nil || cfg.Repositories[0].Text != "writer" {
		t.Fatalf("%+v, %v", cfg, err)
	}
	if cfg, err := load(check("writer", "90"), `text="writer"`); err != nil || cfg.Repositories[0].Text != "writer" {
		t.Errorf("without a check: %+v, %v", cfg, err)
	}

	const (
		name    = "key text in entry 1 of repositories must be a name from [[checks]] that is not in checks of this entry"
		tooLong = "key text in entry 1 of repositories: one publication can run text twice, each check once and secret_scan three times; " +
			"counted so, the time limits add up to more than 180 seconds"
	)
	two := check("scan", "20") + check("writer", "30")
	for _, test := range []struct{ checks, rest, want string }{
		{two, `text="marker"`, name},
		{two, `text=""`, name},
		{two, `text=["writer"]`, name},
		{two, "checks=[\"writer\"]\ntext=\"writer\"", name},
		{check("scan", "40") + check("writer", "31"), scan, tooLong},
		{check("scan", "41") + check("writer", "30"), scan, tooLong},
	} {
		cfg, err := load(test.checks, test.rest)
		if cfg != nil || err == nil || err.Error() != test.want {
			t.Errorf("%s: %+v, %v", test.rest, cfg, err)
		}
	}
	_, err = Load(write(t, "version=1\n[[repositories]]\nalias=\"a\"\ntext=\"writer\""))
	if err == nil || err.Error() != "key text in entry 1 of repositories needs a [forge] table" {
		t.Error(err)
	}
}
