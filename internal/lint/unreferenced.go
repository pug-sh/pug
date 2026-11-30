package lint

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

type srcPos struct {
	file      string
	line, col int
}

type refDecl struct {
	file, name string
	at, lo, hi int
	block      *ast.GenDecl
	used       bool
	exported   bool
}

type refScan struct {
	fset  *token.FileSet
	decls map[srcPos]*refDecl
	recv  map[srcPos]bool
}

// checkUnreferenced covers what deadcode does not: exported constants,
// variables, types and fields, and the sqlc queries it skips as generated code.
// A test counts as a reference, as under deadcode -test; unexported names are
// golangci's unused's.
func checkUnreferenced(root string) ([]string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	pkgs, err := packages.Load(&packages.Config{
		Dir:   root,
		Fset:  fset,
		Tests: true,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports,
	}, "./...")
	if err != nil {
		return nil, fmt.Errorf("loading packages: %w", err)
	}
	if len(pkgs) == 0 {
		return nil, errors.New("loaded no packages")
	}
	s := &refScan{fset: fset, decls: map[srcPos]*refDecl{}, recv: map[srcPos]bool{}}
	seen := map[string]bool{}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			return nil, fmt.Errorf("%s failed to load, so its references would be missed: %w", p.ID, p.Errors[0])
		}
		for _, f := range p.Syntax {
			file := fset.PositionFor(f.Pos(), false).Filename
			if !seen[file] && strings.HasPrefix(file, root+string(filepath.Separator)) {
				seen[file] = true
				s.collect(f, file)
			}
		}
	}
	for _, p := range pkgs {
		for id, obj := range p.TypesInfo.Uses {
			s.use(id.Pos(), obj)
		}
		for e, tv := range p.TypesInfo.Types {
			if lit, ok := e.(*ast.CompositeLit); ok {
				s.useUnkeyed(lit, tv.Type)
			}
		}
	}

	// A block of constants is one enum or registry: one member in use keeps the
	// rest, as in staticcheck's unused.
	liveBlocks := map[*ast.GenDecl]bool{}
	for _, d := range s.decls {
		if d.used && d.block != nil {
			liveBlocks[d.block] = true
		}
	}
	byFile := map[string][]*refDecl{}
	for _, d := range s.decls {
		if d.exported && !d.used && !liveBlocks[d.block] {
			byFile[d.file] = append(byFile[d.file], d)
		}
	}
	out := make([]string, 0, len(byFile))
	for file, ds := range byFile {
		slices.SortFunc(ds, func(a, b *refDecl) int { return cmp.Compare(a.at, b.at) })
		names := make([]string, len(ds))
		for i, d := range ds {
			names[i] = d.name
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%s: unreferenced: %s", filepath.ToSlash(rel), strings.Join(names, ", ")))
	}
	slices.Sort(out)
	return out, nil
}

func (s *refScan) pos(p token.Pos) srcPos {
	q := s.fset.PositionFor(p, false)
	return srcPos{q.Filename, q.Line, q.Column}
}

func (s *refScan) collect(f *ast.File, file string) {
	gen := ast.IsGenerated(f)
	queries := gen && isSqlcQueryFile(f)
	add := func(id *ast.Ident, name string, span ast.Node, block *ast.GenDecl) {
		// An unexported constant is never reported, but its use keeps its block.
		if !id.IsExported() && block == nil {
			return
		}
		// A sibling's use does not keep the block.
		if block != nil {
			span = block
		}
		s.decls[s.pos(id.Pos())] = &refDecl{
			file:     file,
			name:     name,
			at:       s.fset.PositionFor(id.Pos(), false).Offset,
			lo:       s.fset.PositionFor(span.Pos(), false).Offset,
			hi:       s.fset.PositionFor(span.End(), false).Offset,
			block:    block,
			exported: id.IsExported(),
		}
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				continue
			}
			// A type named only by its own methods' receivers is still dead.
			for _, field := range d.Recv.List {
				ast.Inspect(field.Type, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						s.recv[s.pos(id.Pos())] = true
					}
					return true
				})
			}
			if queries {
				recv := strings.TrimPrefix(types.ExprString(d.Recv.List[0].Type), "*")
				add(d.Name, recv+"."+d.Name.Name, d, nil)
			}
		case *ast.GenDecl:
			if gen {
				continue
			}
			var block *ast.GenDecl
			if d.Tok == token.CONST {
				block = d
			}
			for _, spec := range d.Specs {
				switch spec := spec.(type) {
				case *ast.ValueSpec:
					for _, id := range spec.Names {
						add(id, id.Name, spec, block)
					}
				case *ast.TypeSpec:
					add(spec.Name, spec.Name.Name, spec, nil)
					st, ok := spec.Type.(*ast.StructType)
					if !ok {
						continue
					}
					for _, field := range st.Fields.List {
						// A tagged field is filled by reflection: JSON, env, YAML.
						if field.Tag != nil {
							continue
						}
						for _, id := range field.Names {
							add(id, spec.Name.Name+"."+id.Name, field, nil)
						}
					}
				}
			}
		}
	}
}

func (s *refScan) use(at token.Pos, obj types.Object) {
	if obj == nil || !obj.Pos().IsValid() {
		return
	}
	d := s.decls[s.pos(obj.Pos())]
	if d == nil || d.used {
		return
	}
	u := s.fset.PositionFor(at, false)
	if u.Filename == d.file && u.Offset >= d.lo && u.Offset < d.hi {
		return
	}
	if s.recv[srcPos{u.Filename, u.Line, u.Column}] {
		return
	}
	d.used = true
}

// useUnkeyed counts the fields an unkeyed struct literal sets: no identifier
// names them, so Uses never records them.
func (s *refScan) useUnkeyed(lit *ast.CompositeLit, t types.Type) {
	if len(lit.Elts) == 0 {
		return
	}
	if _, ok := lit.Elts[0].(*ast.KeyValueExpr); ok {
		return
	}
	// An elided &T{...} in a []*T literal is typed *T.
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i, e := range lit.Elts {
		s.use(e.Pos(), st.Field(i))
	}
}

// isSqlcQueryFile tells a query file from sqlc's db.go and models.go, whose
// boilerplate no query file can drop.
func isSqlcQueryFile(f *ast.File) bool {
	for _, g := range f.Comments {
		if g.Pos() > f.Package {
			break
		}
		if text := g.Text(); strings.HasPrefix(text, "Code generated by sqlc.") && strings.Contains(text, "\nsource: ") {
			return true
		}
	}
	return false
}
