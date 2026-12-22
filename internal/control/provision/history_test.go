// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/store"
)

// ADR 0148 R3: a check against just one terminal state had left released
// entries blocking routes and DNS moves. Check values, not identifier names.
// Assigning a state is fine. Testing whether it's historical belongs in store.
func TestEntryHistoryHasOnePredicate(t *testing.T) {
	for state, want := range map[string]bool{"closed": true, "released": true, "retired": true, "ready": false, "review": false, "unsure": false, "cleanup": false, "deleting": false, "creating": false} {
		if store.HistoricalEntry(state) != want {
			t.Error(state)
		}
	}
	for _, pattern := range []string{"*.go", "../publish/*.go", "../../revision/cloud.go", "../domains/join.go"} {
		paths, err := filepath.Glob(pattern)
		if err != nil || len(paths) == 0 {
			t.Fatal(pattern, err)
		}
		set := token.NewFileSet()
		var files []*ast.File
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(set, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, file)
		}
		for _, at := range historyComparisons(set, files) {
			t.Errorf("%s compares a terminal state directly, use store.HistoricalEntry", set.Position(at))
		}
	}
}

func historyComparisons(set *token.FileSet, files []*ast.File) []token.Pos {
	// Only local constant values matter. Don't load dependencies or require
	// the other files of the two packages where only one file is in scope.
	cfg := types.Config{Error: func(error) {}}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}}
	_, _ = cfg.Check(files[0].Name.Name, set, files, info)
	var found []token.Pos
	check := func(expr ast.Expr) {
		value := info.Types[expr].Value
		if id, ok := expr.(*ast.Ident); ok {
			if c, ok := info.Uses[id].(*types.Const); ok {
				value = c.Val()
			}
		}
		if value != nil && value.Kind() == constant.String && store.HistoricalEntry(strings.ToLower(constant.StringVal(value))) {
			found = append(found, expr.Pos())
		}
	}
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			switch e := node.(type) {
			case *ast.BinaryExpr:
				if e.Op == token.EQL || e.Op == token.NEQ {
					check(e.X)
					check(e.Y)
				}
			case *ast.CaseClause:
				for _, v := range e.List {
					check(v)
				}
			case *ast.CallExpr:
				if fn, ok := e.Fun.(*ast.SelectorExpr); ok && (fn.Sel.Name == "EqualFold" || fn.Sel.Name == "Contains") {
					for _, arg := range e.Args {
						check(arg)
					}
				}
			case *ast.IndexExpr:
				check(e.Index)
			case *ast.CompositeLit:
				// Include named sets declared separately from a lookup.
				for _, v := range e.Elts {
					if pair, ok := v.(*ast.KeyValueExpr); ok {
						check(pair.Key)
					} else {
						check(v)
					}
				}
			}
			return true
		})
	}
	return found
}

func TestHistoryComparisonForms(t *testing.T) {
	const source = `package example
import ("strings"; "slices")
const old = "ret" + "ired"
const alias = old
func checks(state string) {
	_ = state == alias
	_ = strings.EqualFold(state, "CLOSED")
	_ = slices.Contains([]string{old}, state)
	history := map[string]bool{"released": true}
	_ = history[state]
	_ = history[alias]
	switch state { case old: }
	state = old
}`
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "example.go", source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	got := historyComparisons(set, []*ast.File{file})
	if len(got) != 6 {
		t.Fatalf("caught %d of six comparisons: %v", len(got), got)
	}
}
