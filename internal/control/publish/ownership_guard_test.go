// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// New provider deletes and receipt adoptions must use the same identity
// checks. Inspect method references as well as calls so a method value can't
// silently introduce another writer. ADR 0143 owns its separate receipt path.
func TestDNSOwnershipWriteBoundaries(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fs := token.NewFileSet()
	checked := map[string]bool{"deleteOwned": false, "saveLive": false, "Readdress": false}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := parser.ParseFile(fs, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range src.Decls {
			var fn string
			if d, ok := decl.(*ast.FuncDecl); ok {
				fn = d.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "ownsLive" {
						checked[fn] = true
					}
				case *ast.SelectorExpr:
					allowed := false
					switch x.Sel.Name {
					case "Delete", "DeleteKeepingOne", "DeleteTracked":
						if id, ok := x.X.(*ast.Ident); ok && id.Name == "slices" {
							return true
						}
						allowed = file == "ownership.go" && fn == "deleteOwned"
					case "PutCloudflareRecord":
						allowed = file == "ownership.go" && (fn == "saveLive" || fn == "saveInactive") || file == "guarded.go" && fn == "applyGuarded"
					case "ReaddressCloudflareRecord":
						allowed = file == "fleet.go" && fn == "Readdress"
					default:
						return true
					}
					if !allowed {
						t.Errorf("%s: %s bypasses the DNS ownership guard", fs.Position(x.Pos()), x.Sel.Name)
					}
				}
				return true
			})
		}
	}
	for fn, ok := range checked {
		if !ok {
			t.Errorf("%s must check ownsLive before writing", fn)
		}
	}
}
