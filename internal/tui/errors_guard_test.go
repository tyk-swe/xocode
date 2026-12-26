package tui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestTUIHasNoDirectErrorMethodCalls(t *testing.T) {
	t.Parallel()

	allowlistedFuncs := map[string]map[string]bool{
		"prompts.go": {
			"canRestoreQueuedEdit": true,
		},
	}

	fset := token.NewFileSet()
	var violations []string

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}

		rel := filepath.ToSlash(path)
		allowed := allowlistedFuncs[rel]

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if allowed != nil && allowed[fn.Name.Name] {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 0 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Error" {
					return true
				}
				pos := fset.Position(call.Pos())
				violations = append(violations, pos.String()+" ("+fn.Name.Name+"): route errors through formatError or usererr.Format instead of calling .Error() directly")
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan internal/tui for direct .Error() calls: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("found user-facing .Error() calls bypassing shared formatter:\n%s", strings.Join(violations, "\n"))
	}
}
