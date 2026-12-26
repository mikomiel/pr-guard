//go:build unix

package hook

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
)

func TestConfigured(t *testing.T) {
	all := []config.Check{{Name: "a", Command: []string{"/a"}, Limit: time.Second},
		{Name: "b", Command: []string{"/b", "-x"}, Limit: time.Minute}}
	a := Check{Name: "a", Stage: "check", Args: []string{"/a"}, Limit: time.Second}
	b := Check{Name: "b", Stage: "check", Args: []string{"/b", "-x"}, Limit: time.Minute}
	scanA := a
	scanA.Scan = true
	for name, test := range map[string]struct {
		scan   string
		checks []string
		want   []Check
		none   bool
		err    error
	}{
		"in the order of the repository": {"a", []string{"b", "a"}, []Check{b, scanA}, false, nil},
		"off with a check":               {"off", []string{"a"}, []Check{a}, false, nil},
		"off without a check":            {"off", nil, nil, true, nil},
		"no choice":                      {"", []string{"a"}, nil, false, ErrNoScanChoice},
		"unknown check":                  {"off", []string{"x"}, nil, false, errScan},
		"a scan that would not run":      {"a", []string{"b"}, nil, false, errScan},
	} {
		got, none, err := Configured(all, config.Repository{Checks: test.checks, SecretScan: test.scan})
		if !reflect.DeepEqual(got, test.want) || none != test.none || !errors.Is(err, test.err) {
			t.Errorf("%s: %+v, %v, %v", name, got, none, err)
		}
	}
}

// The example check of docs/cli.md works as the page says.
func TestDocumentedCheck(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	page, err := os.ReadFile("../../docs/cli.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, found := strings.Cut(string(page), "```sh\n#!/bin/sh\n")
	block, _, closed := strings.Cut(block, "```")
	if !found || !closed {
		t.Fatal("no example")
	}
	program := filepath.Join(t.TempDir(), "check")
	if err := os.WriteFile(program, []byte(block), 0o600); err != nil {
		t.Fatal(err)
	}
	// Without the directories grep fails, and that is no pass.
	broken := exec.Command("/bin/sh", program)
	broken.Dir = t.TempDir()
	if out, err := broken.Output(); err == nil || len(out) != 0 {
		t.Errorf("grep failed: %q, %v", out, err)
	}
	f := newFixture(t)
	c := Check{Name: "keys", Stage: "check", Args: []string{"/bin/sh", program}, Limit: time.Minute}
	clean := f.ids("base")[0]
	if res, err := f.Run(t.Context(), c, []string{clean}); err != nil || !res.Passed {
		t.Fatalf("clean: %+v, %v", res, err)
	}
	// Synthetic, and split so that no scanner takes this file for a key.
	header := "-----BEGIN " + "PRIVATE KEY-----\n"
	blob := f.git("\x00\x01"+header+"\x00", "hash-object", "-w", "--stdin")
	plain := f.git("a\n"+header, "hash-object", "-w", "--stdin")
	for name, object := range map[string][2]string{
		"text file":   {f.git("100644 blob "+plain+"\tkey.txt\n", "mktree"), "add a file"},
		"binary file": {f.git("100644 blob "+blob+"\tkey.bin\n", "mktree"), "add a file"},
		"message":     {f.git("", "rev-parse", clean+"^{tree}"), header},
	} {
		commit := f.git(object[1], "-c", "user.name=a", "-c", "user.email=a@example.com",
			"commit-tree", object[0], "-p", clean)
		if res, err := f.Run(t.Context(), c, []string{commit}); err != nil || res.Passed || res.Text != "a private key" {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
	// The same command as the scan of the texts of a publication.
	c.Scan = true
	for _, test := range []struct {
		title  string
		passed bool
	}{{"a title", true}, {header, false}} {
		res, err := f.Texts(t.Context(), c, []Text{{"title", test.title}})
		if err != nil || res != (Result{Passed: test.passed}) {
			t.Errorf("title: %+v, %v", res, err)
		}
	}
}
