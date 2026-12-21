// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/store"
)

// ADR 0148 R3: comparisons against one terminal state had left released
// entries blocking routes and DNS moves. Keep the boundary in store. Server
// receipts have their own, kind-checked predicates there as well.
func TestEntryHistoryHasOnePredicate(t *testing.T) {
	for state, want := range map[string]bool{"closed": true, "released": true, "retired": true, "ready": false, "review": false, "unsure": false, "cleanup": false, "deleting": false, "creating": false} {
		if store.HistoricalEntry(state) != want {
			t.Error(state)
		}
	}
	files := token.NewFileSet()
	check := func(expr ast.Expr) {
		var name string
		switch e := expr.(type) {
		case *ast.BasicLit:
			name, _ = strconv.Unquote(e.Value)
		case *ast.Ident:
			if strings.HasPrefix(e.Name, "state") {
				name = strings.ToLower(strings.TrimPrefix(e.Name, "state"))
			}
		}
		if store.HistoricalEntry(name) {
			t.Errorf("%s compares %s directly, use store.HistoricalEntry", files.Position(expr.Pos()), name)
		}
	}
	for _, dir := range []string{".", "../publish"} {
		paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(paths) == 0 {
			t.Fatal(dir, err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch e := n.(type) {
				case *ast.BinaryExpr:
					if e.Op == token.EQL || e.Op == token.NEQ {
						check(e.X)
						check(e.Y)
					}
				case *ast.CaseClause:
					for _, value := range e.List {
						check(value)
					}
				}
				return true
			})
		}
	}
}
