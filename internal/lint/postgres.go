package lint

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const (
	pgxPkg     = "github.com/jackc/pgx/v5"
	dbreadPkg  = "github.com/pug-sh/pug/internal/gen/repo/dbread"
	dbwritePkg = "github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

var PgType = &analysis.Analyzer{
	Name: "pgtype",
	Doc:  "a Postgres value that can be null is a pgtype value, not a pointer, a database/sql Null type or an untyped any",
	Run:  runPgType,
}

func runPgType(pass *analysis.Pass) (any, error) {
	if path := pass.Pkg.Path(); path == dbreadPkg || path == dbwritePkg {
		checkRepoTypes(pass)
		return nil, nil
	}
	eachFile(pass, func(w *fileWalk, file *ast.File) {
		report := func(n, marked ast.Node, t types.Type) {
			if isGoNull(t) && !w.exempt(marked) {
				pass.Reportf(n.Pos(), "%s crosses to or from Postgres; a value that can be null is a pgtype value", typeName(t))
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				fn := callee(pass, n)
				if !isPgx(fn) {
					return true
				}
				switch fn.Name() {
				case "Exec", "Query", "QueryRow", "Queue":
					for _, arg := range n.Args {
						report(arg, n, pass.TypesInfo.TypeOf(arg))
					}
				case "Scan":
					for _, arg := range n.Args {
						if ptr, ok := pass.TypesInfo.TypeOf(arg).(*types.Pointer); ok {
							report(arg, n, ptr.Elem())
						}
					}
				}
			case *ast.Ident:
				// pgx.RowTo[*time.Time] scans into its type argument.
				if !isPgx(pass.TypesInfo.Uses[n]) || !strings.HasPrefix(n.Name, "RowTo") {
					return true
				}
				for t := range pass.TypesInfo.Instances[n].TypeArgs.Types() {
					report(n, n, t)
				}
			}
			return true
		})
	})
	return nil, nil
}

// checkRepoTypes reads what sqlc generated: the fields of every struct, and what
// each query takes and returns.
func checkRepoTypes(pass *analysis.Pass) {
	report := func(v *types.Var, name string) {
		t := v.Type()
		if s, ok := t.(*types.Slice); ok {
			t = s.Elem()
		}
		if iface, ok := t.Underlying().(*types.Interface); ok && iface.Empty() {
			pass.Reportf(v.Pos(), "%s is untyped because sqlc can't tell its type; cast it in the query, as in nullif(@name::text, '')", name)
			return
		}
		if isGoNull(t) && !isOwnStruct(pass, t) {
			pass.Reportf(v.Pos(), "%s is %s; have sqlc generate a pgtype value for a column that can be null", name, typeName(t))
		}
	}
	scope := pass.Pkg.Scope()
	for _, name := range scope.Names() {
		obj, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		if st, ok := obj.Type().Underlying().(*types.Struct); ok {
			for f := range st.Fields() {
				report(f, name+"."+f.Name())
			}
		}
		named, ok := obj.Type().(*types.Named)
		if !ok || name != "Queries" {
			continue
		}
		for m := range named.Methods() {
			for v := range m.Signature().Params().Variables() {
				report(v, m.Name()+"'s "+v.Name())
			}
			for v := range m.Signature().Results().Variables() {
				report(v, m.Name()+"'s result")
			}
		}
	}
}

// isOwnStruct reports whether t points to a struct of the generated package, as
// what a batch query returns does.
func isOwnStruct(pass *analysis.Pass, t types.Type) bool {
	ptr, ok := t.(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := ptr.Elem().(*types.Named)
	if !ok || named.Obj().Pkg() != pass.Pkg {
		return false
	}
	_, ok = named.Underlying().(*types.Struct)
	return ok
}

func isPgx(obj types.Object) bool {
	if fn, ok := obj.(*types.Func); !ok || fn == nil || fn.Pkg() == nil {
		return false
	}
	path := obj.Pkg().Path()
	return path == pgxPkg || strings.HasPrefix(path, pgxPkg+"/")
}

// isGoNull reports whether t is one of Go's own ways to hold a value that can be
// null: a pointer, or a database/sql Null type.
func isGoNull(t types.Type) bool {
	switch t := types.Unalias(t).(type) {
	case *types.Pointer:
		return true
	case *types.Named:
		return t.Obj().Pkg() != nil && t.Obj().Pkg().Path() == "database/sql" && strings.HasPrefix(t.Obj().Name(), "Null")
	}
	return false
}

func typeName(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string { return p.Name() })
}
