package lint

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"reflect"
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
		literals := argumentLiterals(pass.TypesInfo, file)
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				fn := callee(pass, n)
				switch {
				case !isPgx(fn) || w.exempt(n):
				case fn.Signature().Variadic():
					checkPgxCall(pass, n, fn, literals)
				case fn.Name() == "ForEachRow" && len(n.Args) > 1: // It scans each row into the slice after the rows.
					if lit := resolveArgumentLiteral(pass.TypesInfo, n.Args[1], literals); lit != nil {
						checkPgxDestinations(pass, sliceArguments(pass.TypesInfo, lit))
					}
				}
			case *ast.Ident:
				if isPgx(pass.TypesInfo.Uses[n]) && strings.HasPrefix(n.Name, "RowTo") && !w.exempt(n) {
					checkPgxCollector(pass, n)
				}
			}
			return true
		})
	})
	return nil, nil
}

func checkPgxCall(pass *analysis.Pass, call *ast.CallExpr, fn *types.Func, literals map[types.Object]*ast.CompositeLit) {
	switch fn.Name() {
	case "Exec", "Query", "QueryRow", "Queue", "Scan":
	default:
		return
	}
	info := pass.TypesInfo
	// The fixed parameters are the context and SQL (or just SQL for Queue).
	fixed := fn.Signature().Params().Len() - 1
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		if selection := info.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr {
			fixed++
		}
	}
	if len(call.Args) < fixed {
		return // One call returns all the arguments, as in pool.Exec(statement(ctx)).
	}
	args := call.Args[fixed:]
	if call.Ellipsis.IsValid() {
		lit := resolveArgumentLiteral(info, args[0], literals)
		if lit == nil {
			return
		}
		args = sliceArguments(info, lit)
	}

	if fn.Name() == "Scan" {
		checkPgxDestinations(pass, args)
		return
	}

	rewriter := pgxRewriter(fn.Pkg())
	options := true
	for _, arg := range args {
		if arg == nil {
			options = false
			continue
		}
		t := info.TypeOf(arg)
		if options && rewriter != nil && types.Implements(t, rewriter) {
			if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
				t = ptr.Elem()
			}
			if name := pgxTypeName(t); name == "NamedArgs" || name == "StrictNamedArgs" {
				if lit := resolveArgumentLiteral(info, arg, literals); lit != nil {
					for _, expr := range lit.Elts {
						if entry, ok := expr.(*ast.KeyValueExpr); ok {
							reportPgNull(pass, entry.Value, info.TypeOf(entry.Value))
						}
					}
				}
			}
			continue
		}
		if fn.Name() != "Queue" && options {
			switch pgxTypeName(t) {
			case "QueryExecMode":
				continue
			case "QueryResultFormats", "QueryResultFormatsByOID":
				if fn.Name() != "Exec" {
					continue
				}
			}
		}
		options = false
		reportPgNull(pass, arg, t)
	}
}

// checkPgxDestinations checks what a row is scanned into. A scan takes the
// address of each destination, so only its element type represents the actual
// value read from Postgres.
func checkPgxDestinations(pass *analysis.Pass, destinations []ast.Expr) {
	for _, dest := range destinations {
		if dest == nil {
			continue
		}
		if ptr, ok := pass.TypesInfo.TypeOf(dest).Underlying().(*types.Pointer); ok {
			reportPgNull(pass, dest, ptr.Elem())
		}
	}
}

func reportPgNull(pass *analysis.Pass, n ast.Node, t types.Type) {
	if isGoNull(t) {
		pass.Reportf(n.Pos(), "%s crosses to or from Postgres; a value that can be null is a pgtype value", typeName(t))
	}
}

func pgxRewriter(pkg *types.Package) *types.Interface {
	if pkg.Path() != pgxPkg {
		for _, imported := range pkg.Imports() {
			if imported.Path() == pgxPkg {
				pkg = imported
				break
			}
		}
	}
	if pkg.Path() == pgxPkg {
		if obj := pkg.Scope().Lookup("QueryRewriter"); obj != nil {
			return obj.Type().Underlying().(*types.Interface)
		}
	}
	return nil
}

func pgxTypeName(t types.Type) string {
	if named, ok := types.Unalias(t).(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pgxPkg {
		return named.Obj().Name()
	}
	return ""
}

// sliceArguments puts a slice literal's values in the order that the call gets them,
// since []any{1: a, 0: b} is allowed. An index that is left out stays nil.
func sliceArguments(info *types.Info, lit *ast.CompositeLit) []ast.Expr {
	var args []ast.Expr
	next := 0
	for _, expr := range lit.Elts {
		if entry, ok := expr.(*ast.KeyValueExpr); ok {
			index, _ := constant.Int64Val(constant.ToInt(info.Types[entry.Key].Value))
			next, expr = int(index), entry.Value
		}
		args = append(args, make([]ast.Expr, max(0, next+1-len(args)))...)
		args[next] = expr
		next++
	}
	return args
}

// argumentLiterals tracks local literal initializers when the variable's only
// use is the argument. A second use could mutate it or pass it to other code.
func argumentLiterals(info *types.Info, file *ast.File) map[types.Object]*ast.CompositeLit {
	literals := map[types.Object]*ast.CompositeLit{}
	used := map[types.Object]bool{}
	record := func(n ast.Expr, value ast.Expr) {
		if id, ok := n.(*ast.Ident); ok && id.Name != "_" {
			if obj := info.Defs[id]; obj != nil && obj.Parent() != obj.Pkg().Scope() {
				if lit := resolveArgumentLiteral(info, value, nil); lit != nil {
					literals[obj] = lit
				}
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE && len(n.Lhs) == len(n.Rhs) {
				for i, value := range n.Rhs {
					record(n.Lhs[i], value)
				}
			}
		case *ast.ValueSpec:
			if len(n.Names) == len(n.Values) {
				for i, value := range n.Values {
					record(n.Names[i], value)
				}
			}
		case *ast.Ident:
			if obj := info.Uses[n]; literals[obj] != nil {
				if used[obj] {
					delete(literals, obj)
				}
				used[obj] = true
			}
		}
		return true
	})
	return literals
}

func resolveArgumentLiteral(info *types.Info, expr ast.Expr, literals map[types.Object]*ast.CompositeLit) *ast.CompositeLit {
	expr = ast.Unparen(expr)
	if unary, ok := expr.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		expr = ast.Unparen(unary.X)
	}
	switch expr := expr.(type) {
	case *ast.CompositeLit:
		return expr
	case *ast.Ident:
		return literals[info.Uses[expr]]
	}
	return nil
}

func checkPgxCollector(pass *analysis.Pass, use *ast.Ident) {
	for t := range pass.TypesInfo.Instances[use].TypeArgs.Types() {
		switch use.Name {
		case "RowTo", "RowToAddrOf":
			reportPgNull(pass, use, t)
		case "RowToStructByPos", "RowToAddrOfStructByPos":
			checkPgxStructFields(pass, use, t, false)
		case "RowToStructByName", "RowToAddrOfStructByName", "RowToStructByNameLax", "RowToAddrOfStructByNameLax":
			checkPgxStructFields(pass, use, t, true)
		}
	}
}

func checkPgxStructFields(pass *analysis.Pass, use *ast.Ident, t types.Type, byName bool) {
	row, ok := t.Underlying().(*types.Struct)
	if !ok {
		return
	}
	var checkFields func(*types.Struct)
	checkFields = func(st *types.Struct) {
		for i := range st.NumFields() {
			field := st.Field(i)
			if field.Embedded() {
				if embedded, ok := field.Type().Underlying().(*types.Struct); ok {
					checkFields(embedded)
					continue
				}
			}
			scannable := field.Exported() || byName && field.Embedded()
			if !scannable {
				continue
			}
			tag := reflect.StructTag(st.Tag(i)).Get("db")
			if byName {
				tag, _, _ = strings.Cut(tag, ",")
			}
			if tag != "-" && isGoNull(field.Type()) {
				pass.Reportf(use.Pos(), "%s.%s crosses to or from Postgres as %s; a value that can be null is a pgtype value",
					typeName(t), field.Name(), typeName(field.Type()))
			}
		}
	}
	checkFields(row)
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
