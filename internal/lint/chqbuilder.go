package lint

import (
	"go/ast"
	"go/token"
	"regexp"

	"golang.org/x/tools/go/analysis"
)

var ChqBuilder = &analysis.Analyzer{
	Name: "chqbuilder",
	Doc:  "a ClickHouse SELECT is built with chq.NewQuery; chqtenant can't check a string for its project_id filter",
	Run:  runChqBuilder,
}

// A SELECT with no FROM reads no table, and the builder can't write one. A string
// that starts otherwise, such as "id IN (SELECT id FROM busy)", is a condition of
// a query the builder writes, or a statement it doesn't.
var wholeSelect = regexp.MustCompile(`(?is)^\s*(?:select|with\b.*\bselect)\b.*\bfrom\b`)

// A comment can stand before the SELECT, and a quoted 'from' names no table. A
// quoted name (\x60 is a backtick) is matched whole, so a -- in it starts no comment.
var commentOrQuoted = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/|'(?:[^'\\]|\\.)*'|"[^"]*"|\x60[^\x60]*\x60`)

func runChqBuilder(pass *analysis.Pass) (any, error) {
	switch pass.Pkg.Path() {
	case chqPkg, dbreadPkg, dbwritePkg:
		return nil, nil
	}
	eachFile(pass, func(w *fileWalk, file *ast.File) {
		for _, decl := range file.Decls {
			name := "declaration"
			switch d := decl.(type) {
			case *ast.FuncDecl:
				name = d.Name.Name
			case *ast.GenDecl:
				name = declName(d)
			}
			calls := map[ast.Expr]*ast.CallExpr{}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					for _, arg := range n.Args {
						calls[arg] = n
					}
				case *ast.BasicLit, *ast.BinaryExpr:
					e := n.(ast.Expr)
					call := calls[e]
					if call != nil && isPgx(callee(pass, call)) {
						return false
					}
					if !wholeSelect.MatchString(commentOrQuoted.ReplaceAllString(literalText(pass, e), " ")) {
						return true
					}
					if !w.exempt(e) && (call == nil || !w.exempt(call)) {
						pass.Reportf(e.Pos(), "%s writes a SELECT as a string; build a ClickHouse one with chq.NewQuery, and keep a Postgres one in schema/postgres/queries", name)
					}
					return false
				}
				return true
			})
		}
	})
	return nil, nil
}

// literalText is what a string expression says, with a ? for each part that only
// the running program knows.
func literalText(pass *analysis.Pass, e ast.Expr) string {
	if s, ok := stringConst(pass, e); ok {
		return s
	}
	if b, ok := ast.Unparen(e).(*ast.BinaryExpr); ok && b.Op == token.ADD {
		return literalText(pass, b.X) + literalText(pass, b.Y)
	}
	return "?"
}
