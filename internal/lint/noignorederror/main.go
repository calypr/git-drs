package main

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/unitchecker"
)

var analyzer = &analysis.Analyzer{
	Name: "noignorederror",
	Doc:  "report discarded errors when an assignment keeps another result",
	Run:  run,
}

func main() { unitchecker.Main(analyzer) }

func run(pass *analysis.Pass) (any, error) {
	errorType := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
	check := func(value *ast.Ident, result types.Type) {
		if value != nil && value.Name == "_" && result != nil && types.Implements(result, errorType) {
			pass.Reportf(value.Pos(), "discarded error result in assignment")
		}
	}
	for _, file := range pass.Files {
		ast.Inspect(file, func(node ast.Node) bool {
			var lhs []*ast.Ident
			var rhs []ast.Expr
			switch node := node.(type) {
			case *ast.AssignStmt:
				if len(node.Lhs) < 2 {
					return true
				}
				lhs = make([]*ast.Ident, len(node.Lhs))
				for i, expr := range node.Lhs {
					lhs[i], _ = ast.Unparen(expr).(*ast.Ident)
				}
				rhs = node.Rhs
			case *ast.ValueSpec:
				lhs, rhs = node.Names, node.Values
			default:
				return true
			}
			if len(lhs) < 2 {
				return true
			}
			keepsResult := false
			for _, name := range lhs {
				if name == nil || name.Name != "_" {
					keepsResult = true
					break
				}
			}
			if !keepsResult {
				return true
			}
			if len(rhs) == 1 {
				call, ok := ast.Unparen(rhs[0]).(*ast.CallExpr)
				if !ok {
					return true
				}
				if tuple, ok := pass.TypesInfo.TypeOf(call).(*types.Tuple); ok {
					for i, value := range lhs {
						check(value, tuple.At(i).Type())
					}
				}
			} else if len(lhs) == len(rhs) {
				for i, expr := range rhs {
					if call, ok := ast.Unparen(expr).(*ast.CallExpr); ok {
						check(lhs[i], pass.TypesInfo.TypeOf(call))
					}
				}
			}
			return true
		})
	}
	return nil, nil
}
