package open

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

// An error must give a nil interface, not one with a nil pointer.
func TestOpen(t *testing.T) {
	const address = "https://forge.example"
	// Every forge that pr-guard writes to can say what happened to a label.
	for kind, url := range map[string]string{forge.Forgejo: address, forge.GitHub: "https://github.com", forge.GitLab: address} {
		reader, err := Reader(kind, url, "read")
		if err != nil {
			t.Fatal(err)
		}
		if forge.CanWrite(kind) {
			if _, ok := reader.(forge.HistoryReader); !ok {
				t.Errorf("%s: writable forge lacks history reader", kind)
			}
		}
	}
	for _, url := range []string{address, "https://forge.example/gitlab", "http://127.0.0.1:8080"} {
		gitlabReader, err := Reader(forge.GitLab, url, "read")
		if err != nil || gitlabReader == nil {
			t.Errorf("gitlab %s: %v, %v", url, gitlabReader, err)
			continue
		}
		if writer, err := WriterFrom(gitlabReader, "write"); err != nil || writer == nil {
			t.Errorf("gitlab WriterFrom %s: %v, %v", url, writer, err)
		}
	}
	if writer, err := Writer(forge.GitLab, address, "read", "write"); err != nil || writer == nil {
		t.Errorf("gitlab Writer: %v, %v", writer, err)
	}
	if reader, err := Reader(forge.Forgejo, address, "read"); err != nil || reader == nil {
		t.Errorf("%v, %v", reader, err)
	}
	if writer, err := Writer(forge.Forgejo, address, "read", "write"); err != nil || writer == nil {
		t.Errorf("%v, %v", writer, err)
	}
	if reader, err := Reader(forge.GitHub, "https://github.com", "read"); err != nil || reader == nil {
		t.Errorf("%v, %v", reader, err)
	}
	if writer, err := Writer(forge.GitHub, "https://github.com", "read", "write"); err != nil || writer == nil {
		t.Errorf("GitHub writes: %v, %v", writer, err)
	}
	for _, args := range [][3]string{
		{forge.GitHub, address, "read"},
		{"other", address, "read"},
		{forge.Forgejo, "http://forge.example", "read"},
		{forge.Forgejo, address, ""},
	} {
		if reader, err := Reader(args[0], args[1], args[2]); err == nil || reader != nil {
			t.Errorf("%q: %v, %v", args, reader, err)
		}
		if writer, err := Writer(args[0], args[1], args[2], "write"); err == nil || writer != nil {
			t.Errorf("%q: %v, %v", args, writer, err)
		}
	}
	if writer, err := Writer(forge.Forgejo, address, "read", "read"); err == nil || writer != nil {
		t.Errorf("one token: %v, %v", writer, err)
	}
	if writer, err := Writer(forge.GitHub, "https://github.com", "read", "read"); err == nil || writer != nil {
		t.Errorf("github one token: %v, %v", writer, err)
	}
	if writer, err := Writer(forge.GitLab, address, "read", "read"); err == nil || writer != nil {
		t.Errorf("gitlab one token: %v, %v", writer, err)
	}
}

// Forgejo and GitHub have two parts, so a name of a nested group is refused.
func TestCheckRepository(t *testing.T) {
	for _, kind := range []string{forge.Forgejo, forge.GitHub} {
		for name, valid := range map[string]bool{
			"owner/name": true, "o/.name_-2": true,
			"": false, "owner": false, "/name": false, "owner/": false, "owner/..": false, "./name": false,
			"owner/na me": false, "group/subgroup/project": false,
		} {
			if err := CheckRepository(kind, name); (err == nil) != valid {
				t.Errorf("%s %q: %v", kind, name, err)
			}
		}
	}
	for name, valid := range map[string]bool{
		"owner/name": true, "o.o/name": true, "group/subgroup/project": true, "a/b/c/d": true,
		"": false, "owner": false, "/name": false, "owner/": false,
		"group//project": false, "group/../project": false, "owner/na me": false,
	} {
		if err := CheckRepository(forge.GitLab, name); (err == nil) != valid {
			t.Errorf("%s %q: %v", forge.GitLab, name, err)
		}
	}
	if CheckRepository(forge.Forgejo, "o.o/name") != nil || CheckRepository(forge.GitHub, "o.o/name") == nil {
		t.Error("only a GitHub owner has no dot")
	}
	if CheckRepository("other", "owner/name") == nil {
		t.Error("an unknown kind")
	}
}

func TestWriterFrom(t *testing.T) {
	for kind, url := range map[string]string{forge.Forgejo: "https://forge.example", forge.GitHub: "https://github.com", forge.GitLab: "https://forge.example"} {
		reader, err := Reader(kind, url, "read")
		if err != nil {
			t.Fatal(err)
		}
		if writer, err := WriterFrom(reader, "write"); err != nil || writer == nil {
			t.Errorf("%s valid: %v, %v", kind, writer, err)
		}
		if writer, err := WriterFrom(reader, "read"); err == nil || writer != nil {
			t.Errorf("%s same token: %v, %v", kind, writer, err)
		}
	}
	for _, reader := range []forge.Reader{nil, stubReader{}} {
		if writer, err := WriterFrom(reader, "write"); err == nil || writer != nil {
			t.Errorf("%T: %v, %v", reader, writer, err)
		}
	}
}

type stubReader struct{ forge.Reader }

func TestLoopbackReader(t *testing.T) {
	for _, addr := range []string{"http://127.0.0.1:12345", "http://[::1]:12345"} {
		if reader, err := LoopbackReader(forge.GitHub, addr, "read"); err != nil || reader == nil {
			t.Errorf("github %q: %v, %v", addr, reader, err)
		}
	}
	for _, args := range [][3]string{
		{forge.GitHub, "https://api.github.com", "read"},
		{forge.GitHub, "http://example.com", "read"},
		{forge.GitHub, "http://localhost:12345", "read"},
		{forge.GitHub, "http://user:pass@127.0.0.1:12345", "read"},
		{forge.GitHub, "http://127.0.0.1:12345?x=1", "read"},
		{forge.GitHub, "http://127.0.0.1:12345#frag", "read"},
		{forge.GitHub, "http://127.0.0.1:12345", ""},
		{forge.Forgejo, "http://127.0.0.1:12345", "read"},
		{forge.GitLab, "http://127.0.0.1:12345", "read"},
		{"other", "http://127.0.0.1:12345", "read"},
	} {
		if reader, err := LoopbackReader(args[0], args[1], args[2]); err == nil || reader != nil {
			t.Errorf("%q: %v, %v", args, reader, err)
		}
	}
}

func TestLoopbackTestOnly(t *testing.T) {
	const root = "../../.."
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != root && strings.HasPrefix(entry.Name(), ".") {
			return fs.SkipDir
		}
		if entry.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if strings.HasPrefix(name, "internal/forge/open/") || strings.HasPrefix(name, "internal/forge/github/") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && (id.Name == "LoopbackReader" || id.Name == "NewLoopback") {
				t.Errorf("%s references %s outside test code", name, id.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A driver is a package below internal/forge, other than this one and the tests
// of the drivers. Only this package and the driver itself import it. The test reads the files of every
// system, also test files.
func TestDriverImports(t *testing.T) {
	const root, drivers = "../../..", "github.com/mikomiel/pr-guard/internal/forge/"
	seen := false
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != root && strings.HasPrefix(entry.Name(), ".") {
			return fs.SkipDir
		}
		if entry.IsDir() || filepath.Ext(path) != ".go" {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		for _, spec := range file.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			driver, found := strings.CutPrefix(imported, drivers)
			if driver == "forgetest" && !strings.HasSuffix(name, "_test.go") {
				t.Errorf("%s imports the tests of the drivers", name)
			}
			if !found || driver == "open" || driver == "forgetest" {
				continue
			}
			switch {
			case strings.HasPrefix(name, "internal/forge/open/"):
				seen = true
			case !strings.HasPrefix(name, "internal/forge/"+driver+"/"):
				t.Errorf("%s imports the driver %s", name, driver)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Error("the import of the driver in this package was not found")
	}
}
