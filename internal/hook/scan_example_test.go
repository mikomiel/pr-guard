//go:build unix

package hook

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The secret scan of docs/cli.md works as the page says. scripts/scan.sh runs
// this test in CI, where gitleaks must not be missing.
func TestScanExample(t *testing.T) {
	gitleaks, err := exec.LookPath("gitleaks")
	if err != nil {
		if os.Getenv("PR_GUARD_NEED_GITLEAKS") != "" {
			t.Fatal("gitleaks is not on PATH")
		}
		t.Skip("gitleaks is not on PATH")
	}
	page, err := os.ReadFile("../../docs/cli.md")
	if err != nil {
		t.Fatal(err)
	}
	_, part, found := strings.Cut(string(page), "#### A secret scan with gitleaks\n")
	_, script, started := strings.Cut(part, "```sh\n")
	script, part, closed := strings.Cut(script, "```\n")
	_, settings, configured := strings.Cut(part, "```toml\n")
	settings, _, ended := strings.Cut(settings, "```")
	if !found || !started || !closed || !configured || !ended {
		t.Fatal("no example")
	}
	dir := t.TempDir()
	program, config := filepath.Join(dir, "scan"), filepath.Join(dir, "gitleaks.toml")
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}

	f := newFixture(t)
	scan := func(gitleaks, config string) Check {
		return Check{Name: "secrets", Stage: "check", Args: []string{program, gitleaks, config}, Limit: time.Minute, Scan: true}
	}
	c := scan(gitleaks, config)
	base := f.ids("base")[0]
	// commit adds a commit on parent whose tree holds only the given file.
	commit := func(parent, name, content, message string) string {
		blob := f.git(content, "hash-object", "-w", "--stdin")
		tree := f.git("100644 blob "+blob+"\t"+name+"\n", "mktree")
		return f.git(message, "-c", "user.name=a", "-c", "user.email=a@example.com", "commit-tree", tree, "-p", parent)
	}
	// Synthetic, and made here so that no scanner finds a key in this file.
	sum := sha256.Sum256([]byte("example"))
	value := hex.EncodeToString(sum[:16])
	key := "api_key=" + value + "\n"

	clean := commit(base, "a.txt", "a\n", "a change")
	if res, err := f.Run(t.Context(), c, []string{clean}); err != nil || !res.Passed {
		t.Fatalf("clean: %+v, %v", res, err)
	}
	added := commit(base, "a.txt", key, "add")
	ignored := commit(base, ".gitleaksignore", "stdin:generic-api-key:1\n", "ignore")
	allowAll := commit(ignored, ".gitleaks.toml", "[allowlist]\nregexes = ['.*']\n", "allow all")
	for name, commits := range map[string][]string{
		"text file":   {added},
		"binary file": {commit(base, "a.bin", "\x7fELF\x02\x01\x01\x00\x00\x00"+key+"\x00", "add")},
		// The second commit removes the file again.
		"earlier commit": {added, commit(added, "b.txt", "b\n", "remove")},
		"message":        {commit(base, "a.txt", "a\n", key)},
		"file name":      {commit(base, "api_key="+value, "a\n", "add")},
		"allow comment":  {commit(base, "a.txt", strings.TrimSpace(key)+" # gitleaks:"+"allow\n", "add")},
		"settings files": {ignored, allowAll, commit(allowAll, "a.txt", key, "add")},
	} {
		if res, err := f.Run(t.Context(), c, commits); err != nil || res.Passed {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
	for name, test := range map[string]struct {
		texts  []Text
		passed bool
	}{
		"clean texts": {[]Text{{"title", "a title"}, {"body", "a body"}}, true},
		"title":       {[]Text{{"title", key}}, false},
		// The first text of the stream must not make gitleaks skip it.
		"like a binary file": {[]Text{{"body", "%PDF-1.7\n" + key}, {"title", "a title"}}, false},
	} {
		if res, err := f.Texts(t.Context(), c, test.texts); err != nil || res.Passed != test.passed {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}

	for name, broken := range map[string]Check{
		"no gitleaks":      scan(filepath.Join(dir, "gitleaks"), config),
		"gitleaks fails":   scan("/bin/sh", config),
		"no configuration": scan(gitleaks, filepath.Join(dir, "none.toml")),
	} {
		if res, err := f.Texts(t.Context(), broken, []Text{{"title", "a title"}}); err == nil || res.Passed {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}

	// By hand, as an operator tries it: no value in the output, and no relative path.
	work := t.TempDir()
	if err := os.Mkdir(filepath.Join(work, "files"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "files", "title"), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "relative.toml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	// Also an operator who makes gitleaks print each finding gets no value.
	verbose := filepath.Join(dir, "verbose")
	if err := os.WriteFile(verbose, []byte("#!/bin/sh\nexec '"+gitleaks+"' \"$@\" --verbose\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(program, verbose, config)
	cmd.Dir = work
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "REDACTED") ||
		!strings.Contains(string(out), `"refused"`) || strings.Contains(string(out), value) {
		t.Errorf("by hand: %q, %v", out, err)
	}
	cmd = exec.Command(program, gitleaks, "relative.toml")
	cmd.Dir = work
	if out, err := cmd.Output(); err == nil || len(out) != 0 {
		t.Errorf("relative configuration: %q, %v", out, err)
	}
}
