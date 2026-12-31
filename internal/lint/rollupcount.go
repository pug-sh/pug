package lint

import (
	"go/ast"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const rollup30mPkg = "github.com/pug-sh/pug/internal/core/insights/rollup30m"

var RollupCount = &analysis.Analyzer{
	Name: "rollupcount",
	Doc:  "a count read from an event rollup is cnt plus correction; cnt alone still has what a repair took off",
	Run:  runRollupCount,
}

var (
	cntName        = regexp.MustCompile(`\bcnt\b`)
	cntDefinition  = regexp.MustCompile(`(?i)\bas\s+cnt\b`) // puglint:exempt (a result called cnt, of whatever table)
	correctionName = regexp.MustCompile(`\bcorrection\b`)
	columnNames    = regexp.MustCompile(`^[\w\s,.]*$`)
)

func runRollupCount(pass *analysis.Pass) (any, error) {
	if pass.Pkg.Path() == rollup30mPkg { // it writes the counts
		return nil, nil
	}
	eachFile(pass, func(w *fileWalk, file *ast.File) {
		if ast.IsGenerated(file) { // sqlc's queries, whose cnt is a count of Postgres rows
			return
		}
		for _, decl := range file.Decls {
			name := "declaration"
			switch d := decl.(type) {
			case *ast.FuncDecl:
				name = d.Name.Name
			case *ast.GenDecl:
				name = declName(d)
			}
			// check reports those of exprs that read cnt without correction. A query that only passes the
			// two on may name them apart. It marks exprs, and the parts of a concatenation, as checked.
			checked := map[ast.Expr]bool{}
			check := func(exprs ...ast.Expr) {
				texts := make([]string, len(exprs))
				var passedOn strings.Builder // the names of all columns that no expression works on
				for i, e := range exprs {
					texts[i] = literalText(pass, e)
					markParts(checked, e)
					if columnNames.MatchString(texts[i]) {
						passedOn.WriteString(texts[i] + " ")
					}
				}
				for i, e := range exprs {
					reads := texts[i]
					if columnNames.MatchString(reads) {
						reads = passedOn.String()
					}
					if correctionName.MatchString(reads) {
						continue
					}
					if cntName.MatchString(cntDefinition.ReplaceAllString(texts[i], "")) && !w.exempt(e) {
						pass.Reportf(e.Pos(), "%s reads an event rollup's cnt without its correction; use rollupNet, rollupCount or rollupCountIf of internal/core/insights", name)
					}
				}
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if isQueryExpr(pass, n) {
						check(n.Args...)
					}
				case *ast.BasicLit, *ast.BinaryExpr:
					// Outside a query, cnt alone is the name of some result.
					if e := n.(ast.Expr); !checked[e] && literalText(pass, e) != "cnt" {
						check(e)
					}
				}
				return true
			})
		}
	})
	return nil, nil
}

// markParts marks a string expression and the parts it is put together from. A call among them has
// strings of its own, which it leaves.
func markParts(marked map[ast.Expr]bool, e ast.Expr) {
	marked[e] = true
	switch e := e.(type) {
	case *ast.ParenExpr:
		markParts(marked, e.X)
	case *ast.BinaryExpr:
		markParts(marked, e.X)
		markParts(marked, e.Y)
	}
}
