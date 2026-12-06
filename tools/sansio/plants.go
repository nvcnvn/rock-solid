package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
	"unicode"

	"golang.org/x/tools/go/analysis"
)

// isPlant reports whether name is a plant's: Plant followed by an upper-case letter.
func isPlant(name string) bool {
	rest, ok := strings.CutPrefix(name, "Plant")
	return ok && rest != "" && unicode.IsUpper(rune(rest[0]))
}

// checkPlants reports a Plant* method called or taken as a value, and a Plant* field assigned,
// addressed or keyed in a literal: only a test may set a plant.
func checkPlants(pass *analysis.Pass, file *ast.File) {
	field := func(e ast.Expr) *ast.SelectorExpr {
		s, ok := ast.Unparen(e).(*ast.SelectorExpr)
		if !ok || !isPlant(s.Sel.Name) {
			return nil
		}
		if v, ok := pass.TypesInfo.Uses[s.Sel].(*types.Var); ok && v.IsField() {
			return s
		}
		return nil
	}
	report := func(n ast.Node, name string) {
		pass.Reportf(n.Pos(), "%s sets a plant outside a _test.go file: only a test may", name)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if _, ok := pass.TypesInfo.Uses[n.Sel].(*types.Func); ok && isPlant(n.Sel.Name) {
				report(n.Sel, n.Sel.Name)
			}
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				if s := field(l); s != nil {
					report(s.Sel, s.Sel.Name)
				}
			}
		case *ast.UnaryExpr:
			if s := field(n.X); s != nil && n.Op == token.AND {
				report(s.Sel, s.Sel.Name)
			}
		case *ast.KeyValueExpr:
			if k, ok := n.Key.(*ast.Ident); ok && isPlant(k.Name) {
				if v, ok := pass.TypesInfo.Uses[k].(*types.Var); ok && v.IsField() {
					report(k, k.Name)
				}
			}
		}
		return true
	})
}
