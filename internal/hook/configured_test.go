//go:build unix

package hook

import (
	"crypto/sha256"
	"errors"
	"fmt"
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

// The example check of docs/configuration.md works as the page says.
func TestDocumentedCheck(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	page, err := os.ReadFile("../../docs/configuration.md")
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

// The Gitleaks example of docs/configuration.md works as the page says. The test needs
// Gitleaks and python3 and downloads nothing.
func TestDocumentedGitleaks(t *testing.T) {
	gitleaks, err := exec.LookPath("gitleaks")
	if err != nil {
		t.Skip("no gitleaks")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	page, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(page), "\n#### Scan with Gitleaks\n")
	before, block, _ := strings.Cut(section, "```python\n#!/usr/bin/python3 -I\n")
	block, _, closed := strings.Cut(block, "```")
	_, settings, found := strings.Cut(before, "```toml\n[extend]\n")
	settings, _, _ = strings.Cut(settings, "```")
	if !found || !closed {
		t.Fatal("no example")
	}
	dir := t.TempDir()
	program, config := filepath.Join(dir, "scan"), filepath.Join(dir, "gitleaks.toml")
	if err := errors.Join(os.WriteFile(program, []byte(block), 0o600),
		os.WriteFile(config, []byte("[extend]\n"+settings), 0o600)); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	stderr := &strings.Builder{}
	f.Stderr = stderr
	c := Check{Name: "secrets", Stage: "check", Args: []string{python, "-I", program, gitleaks, config}, Limit: time.Minute}
	clean := f.ids("base")[0]
	if res, err := f.Run(t.Context(), c, []string{clean}); err != nil || !res.Passed {
		t.Fatalf("clean: %+v, %v", res, err)
	}

	// Synthetic, and made here so that no scanner takes this file for a token.
	value := fmt.Sprintf("%x", sha256.Sum256([]byte("example")))[:36]
	token, key := "ghp_"+value, "api_key="+value
	allow := token + " # gitleaks:" + "allow\n"
	elf := "\x7fELF\x02\x01\x01\x00\xff"
	tree := func(entries ...string) string { // Pairs of a name and its content.
		var list strings.Builder
		for i := 0; i < len(entries); i += 2 {
			fmt.Fprintf(&list, "100644 blob %s\t%s\n", f.git(entries[i+1], "hash-object", "-w", "--stdin"), entries[i])
		}
		return f.git(list.String(), "mktree")
	}
	for name, test := range map[string]struct{ tree, message, want string }{
		"text file":      {tree("a.txt", "a\n"+token+"\n"), "add", "a.txt"},
		"two files":      {tree("a.txt", token, "b.txt", "b", "c.txt", "c "+token), "add", "a.txt, c.txt"},
		"binary file":    {tree("a.bin", elf+token+"\x00\xfe"), "add", "a.bin"},
		"end in binary":  {tree("a.bin", elf+key+"\x00\xfe"), "add", "a.bin"},
		"tar file":       {tree("a.tar", strings.Repeat("\x00", 257)+"ustar\x00"+token), "add", "a.tar"},
		"PDF file":       {tree("a.pdf", "%PDF-1.7\n"+token+"\n"), "add", "a.pdf"},
		"inline comment": {tree("a.txt", allow), "add", "a.txt"},
		"settings in the commit": {tree(".gitleaks.toml", "[allowlist]\npaths = ['.*']\nregexes = ['.*']\n",
			".gitleaksignore", "a.txt:github-pat:1\n", "a.txt", token), "add", "a.txt"},
		"message": {tree("a.txt", "a"), "add " + token, "commit "},
		"path":    {tree(token, token), "add", "a path"},
	} {
		id := f.git(test.message, "-c", "user.name=a", "-c", "user.email=a@example.com",
			"commit-tree", test.tree, "-p", clean)
		if name == "message" {
			test.want += id
		}
		if res, err := f.Run(t.Context(), c, []string{id}); err != nil || res != (Result{Text: "a secret in " + test.want}) {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
	for _, field := range []string{"message", "title", "body", "reason"} {
		if res, err := f.Texts(t.Context(), c, []Text{{field, allow}}); err != nil || res != (Result{Text: "a secret in " + field}) {
			t.Errorf("%s: %+v, %v", field, res, err)
		}
		if res, err := f.Texts(t.Context(), c, []Text{{field, "a text"}}); err != nil || !res.Passed {
			t.Errorf("clean %s: %+v, %v", field, res, err)
		}
	}
	// Without the program or its settings nothing is known, and that is no pass.
	none := filepath.Join(dir, "none")
	for name, args := range map[string][]string{"no program": {none, config}, "no settings": {gitleaks, none}} {
		broken := c
		broken.Args = append([]string{python, "-I", program}, args...)
		if res, err := f.Run(t.Context(), broken, []string{clean}); err == nil || res != (Result{}) {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
	if strings.Contains(stderr.String(), value) {
		t.Error("the diagnostics hold the token")
	}
}
