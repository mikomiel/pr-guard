//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// "config check" reads the token and says only whether that worked.
func TestConfigCheckToken(t *testing.T) {
	const value = "synthetic-marker-value"
	dir := t.TempDir()
	token := filepath.Join(dir, "synthetic-marker")
	if err := os.WriteFile(token, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(dir, "ran")
	check := func(ctx context.Context, source string) (int, string, string) {
		path := configFile(t)
		content := "version = 1\n[forge]\nkind = \"forgejo\"\nurl = \"https://forge.example\"\ntoken = " + source + "\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		code := runCLI(ctx, []string{"config", "check", "--config", path}, nil, &out, &diag, nil)
		if all := out.String() + diag.String(); strings.Contains(all, "synthetic-marker") {
			t.Errorf("%s shows a value: %q", source, all)
		}
		return code, out.String(), diag.String()
	}
	command := func(script string) string { return `{ command = ["/bin/sh", "-c", "` + script + `"] }` }
	for _, source := range []string{`{ file = "` + token + `" }`, command("echo x >>" + ran + "; echo " + value)} {
		if code, out, diag := check(t.Context(), source); code != 0 || out != "{\"outcome\":\"ok\"}\n" || diag != "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", source, code, out, diag)
		}
	}
	if runs, err := os.ReadFile(ran); err != nil || string(runs) != "x\n" {
		t.Errorf("the command did not run once: %q, %v", runs, err)
	}
	for source, want := range map[string]string{
		`{ file = "` + token + `x" }`:            "the token file does not exist",
		command("echo " + value + "; exit 7"):    "the token command failed: exit status 7",
		command("echo " + value + "; echo more"): "the token is not one line of printable ASCII without spaces",
	} {
		if code, out, diag := check(t.Context(), source); code != 3 || out != "{\"outcome\":\"refused\"}\n" || diag != "pr-guard: key forge.token: "+want+"\n" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", want, code, out, diag)
		}
	}
	write := command("echo "+value) + "\nwrite_token = { file = \"" + token + "x\" }"
	if code, _, diag := check(t.Context(), write); code != 3 || diag != "pr-guard: key forge.write_token: the token file does not exist\n" {
		t.Errorf("write token: exit %d, stderr %q", code, diag)
	}
	for other, want := range map[string]string{value: "keys forge.token and forge.write_token must not give the same token", value + "x": ""} {
		write = command("echo "+value) + "\nwrite_token = " + command("echo "+other+";:")
		if _, _, diag := check(t.Context(), write); want == "" && diag != "" || want != "" && diag != "pr-guard: "+want+"\n" {
			t.Errorf("two tokens: stderr %q", diag)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if code, out, diag := check(ctx, command("echo "+value)); code != 130 || out != "{\"outcome\":\"canceled\"}\n" || diag != "pr-guard: canceled\n" {
		t.Errorf("canceled: exit %d, stdout %q, stderr %q", code, out, diag)
	}
}

// "config check" names the choice about the secret scan of each repository and
// runs no check.
func TestConfigCheckScan(t *testing.T) {
	dir := t.TempDir()
	token, ran := filepath.Join(dir, "token"), filepath.Join(dir, "ran")
	if err := os.WriteFile(token, []byte("synthetic-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	content := "version = 1\n[forge]\nkind = \"forgejo\"\nurl = \"https://forge.example\"\ntoken = { file = \"" + token + "\" }\n" +
		"[[checks]]\nname = \"scan\"\ncommand = [\"/bin/sh\", \"-c\", \"echo >" + ran + "\"]\n"
	for i, scan := range []string{"checks = [\"scan\"]\nsecret_scan = \"scan\"", `secret_scan = "off"`, ""} {
		n := strconv.Itoa(i)
		content += "[[repositories]]\nalias = \"a" + n + "\"\nrepository = \"o/n" + n + "\"\n" + scan + "\n"
	}
	path := configFile(t)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	code := runCLI(t.Context(), []string{"config", "check", "--config", path}, nil, &out, &diag, nil)
	const want = `{"outcome":"ok","repositories":[{"alias":"a0","secret_scan":"scan"},{"alias":"a1","secret_scan":"off"},{"alias":"a2","secret_scan":null}]}` + "\n"
	if code != 0 || out.String() != want || diag.Len() != 0 {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), diag.String())
	}
	if _, err := os.Stat(ran); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a check ran: %v", err)
	}
}
