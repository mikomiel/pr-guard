package publish

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Only Push pushes a commit, and only DeleteBranch deletes a branch. A new use of
// the Git subcommand or a new caller of one of them fails here. Add a caller only with a test that its checks
// run.
func TestPushCallers(t *testing.T) {
	want := map[string]int{
		// publish of the built-in backend: a new commit and a finished one.
		`internal/backend/publish.go Push`: 2,
		// refresh: the merge, or a commit that is only in the workspace.
		`internal/backend/refresh.go Push`:        1,
		`internal/gitcmd/gitcmd.go "push"`:        1, // The list of subcommands.
		`internal/gitcmd/process.go "push"`:       1, // It may use the network.
		`internal/forge/github/checks.go "push"`:  1, // The name of a GitHub event.
		`internal/publish/push.go "push"`:         1, // Push itself.
		`internal/publish/push.go Push`:           1, // Its declaration.
		`internal/publish/delete.go "push"`:       1, // DeleteBranch itself.
		`internal/publish/delete.go DeleteBranch`: 1, // Its declaration.
		`internal/backend/retire.go DeleteBranch`: 1,
		`cmd/pr-guard/cleanup.go DeleteBranch`:    1, // Cleanup of landed branches.
		// The test backend, which the program does not import.
		`internal/sandbox/forge/forge.go Push`: 1, // Its own method.
	}
	got := map[string]int{}
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if path != root && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.BasicLit:
				if text, err := strconv.Unquote(node.Value); err == nil && text == "push" {
					got[rel+` "push"`]++
				}
			case *ast.Ident: // Also a value, or under another name of the package.
				if node.Name == "Push" || node.Name == "DeleteBranch" {
					got[rel+" "+node.Name]++
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Errorf("uses of push:\n%v\nwant:\n%v", got, want)
	}
}
