//go:build linux

// Package p2oracle is a compiler-only witness. It must not import the
// Product, graph, extractor, resolver, or fixture mapping.
package p2oracle

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

type span struct {
	Path  string `json:"path"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

type symbol struct {
	Name        string `json:"name"`
	Package     string `json:"package,omitempty"`
	Kind        string `json:"kind"`
	Declaration *span  `json:"declaration,omitempty"`
}

type fact struct {
	Site      span    `json:"site"`
	Role      string  `json:"role"`
	Object    *symbol `json:"object,omitempty"`
	Type      *symbol `json:"type,omitempty"`
	Value     *string `json:"value,omitempty"`
	Slot      *int    `json:"slot,omitempty"`
	Call      *span   `json:"call,omitempty"`
	Parameter *symbol `json:"parameter,omitempty"`
	Auxiliary *symbol `json:"auxiliary,omitempty"`
}

type packageFiles struct {
	files []*ast.File
	info  *types.Info
	pkg   *types.Package
}

type oracle struct {
	fset     *token.FileSet
	module   string
	version  string
	external types.Importer
	inputs   map[string][]*ast.File
	files    map[string]string
	loaded   map[string]packageFiles
	loading  map[string]bool
}

func (o *oracle) Import(name string) (*types.Package, error) {
	if name != o.module && !strings.HasPrefix(name, o.module+"/") {
		// The sealed fixtures use no third-party deps. Explicitly refuse them.
		switch name {
		case "os", "os/exec", "slices", "testing":
			return o.external.Import(name)
		default:
			return nil, fmt.Errorf("unexpected external import %q", name)
		}
	}
	if p, ok := o.loaded[name]; ok {
		return p.pkg, nil
	}
	if o.loading[name] || len(o.inputs[name]) == 0 {
		return nil, fmt.Errorf("cyclic or missing local package %q", name)
	}
	o.loading[name] = true
	defer delete(o.loading, name)
	info := &types.Info{
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Types:      map[ast.Expr]types.TypeAndValue{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Implicits:  map[ast.Node]types.Object{},
	}
	cfg := types.Config{Importer: o, GoVersion: o.version}
	pkg, err := cfg.Check(name, o.fset, o.inputs[name], info)
	if err != nil {
		return nil, err
	}
	o.loaded[name] = packageFiles{o.inputs[name], info, pkg}
	return pkg, nil
}

func (o *oracle) node(n ast.Node) span {
	a, b := o.fset.PositionFor(n.Pos(), false), o.fset.PositionFor(n.End(), false)
	return span{a.Filename, a.Offset, b.Offset}
}

func (o *oracle) symbol(obj types.Object) *symbol {
	if obj == nil {
		return nil
	}
	s := &symbol{Name: obj.Name(), Kind: fmt.Sprintf("%T", obj)}
	if p := obj.Pkg(); p != nil {
		s.Package = p.Path()
	}
	if p, ok := obj.(*types.PkgName); ok {
		s.Package = p.Imported().Path()
	}
	// token.Pos is relative to a FileSet and can collide numerically with
	// positions from the stdlib importer's separate FileSet.
	if p := obj.Pkg(); p != nil && (p.Path() == o.module || strings.HasPrefix(p.Path(), o.module+"/")) {
		pos := o.fset.PositionFor(obj.Pos(), false)
		if _, ok := o.files[pos.Filename]; ok {
			s.Declaration = &span{pos.Filename, pos.Offset, pos.Offset + len(obj.Name())}
		}
	}
	return s
}

func (o *oracle) named(t types.Type) *symbol {
	if t == nil {
		return nil
	}
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	if n, ok := t.(*types.Named); ok {
		return o.symbol(n.Obj())
	}
	if b, ok := t.(*types.Basic); ok {
		return o.symbol(types.Universe.Lookup(b.Name()))
	}
	return nil
}

func objectOf(info *types.Info, expr ast.Expr) types.Object {
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return info.ObjectOf(x)
	case *ast.SelectorExpr:
		if sel := info.Selections[x]; sel != nil {
			return sel.Obj()
		}
		return info.Uses[x.Sel]
	}
	return nil
}

func (o *oracle) facts(p packageFiles) []fact {
	var rows []fact
	for _, f := range p.files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				fn := o.symbol(p.info.Defs[x.Name])
				for _, field := range x.Type.Params.List {
					for _, name := range field.Names {
						rows = append(rows, fact{Site: o.node(name), Role: "parameter-owner", Object: o.symbol(p.info.Defs[name]), Auxiliary: fn})
					}
				}
				if x.Recv != nil {
					for _, r := range x.Recv.List {
						at := r.Type
						if star, ok := at.(*ast.StarExpr); ok {
							at = star.X
						}
						rows = append(rows, fact{Site: o.node(at), Role: "receiver", Object: fn, Type: o.named(p.info.TypeOf(r.Type))})
					}
				}
			case *ast.AssignStmt:
				if len(x.Lhs) == len(x.Rhs) {
					for i, rhs := range x.Rhs {
						rows = append(rows, fact{Site: o.node(rhs), Role: "assignment", Object: o.symbol(objectOf(p.info, rhs)), Auxiliary: o.symbol(objectOf(p.info, x.Lhs[i]))})
					}
				}
			case *ast.Ident:
				if used := p.info.Uses[x]; used != nil && p.info.Defs[x] != nil {
					rows = append(rows, fact{Site: o.node(x), Role: "embedded-type", Object: o.symbol(used)})
				}
				if obj := p.info.ObjectOf(x); obj != nil {
					role := "use"
					if p.info.Defs[x] != nil {
						role = "declaration"
					}
					rows = append(rows, fact{Site: o.node(x), Role: role, Object: o.symbol(obj), Type: o.named(obj.Type())})
					if role == "use" {
						if t := p.info.TypeOf(x); t != nil {
							if _, ok := t.Underlying().(*types.Chan); ok {
								rows = append(rows, fact{Site: o.node(x), Role: "channel", Object: o.symbol(obj)})
							}
						}
					}
				}
			case *ast.SelectorExpr:
				if obj := objectOf(p.info, x); obj != nil {
					rows = append(rows, fact{Site: o.node(x), Role: "selection", Object: o.symbol(obj), Type: o.named(obj.Type())})
				}
			case *ast.ImportSpec:
				obj := p.info.Implicits[x]
				if x.Name != nil {
					obj = p.info.Defs[x.Name]
				}
				rows = append(rows, fact{Site: o.node(x.Path), Role: "import", Object: o.symbol(obj)})
			case *ast.CallExpr:
				at, obj := o.node(x), objectOf(p.info, x.Fun)
				rows = append(rows, fact{Site: at, Role: "call", Object: o.symbol(obj), Type: o.named(p.info.TypeOf(x))})
				var params *types.Tuple
				if t := p.info.TypeOf(x.Fun); t != nil {
					if sig, ok := t.Underlying().(*types.Signature); ok && !sig.Variadic() {
						params = sig.Params()
					}
				}
				for i, a := range x.Args {
					slot := i
					r := fact{Site: o.node(a), Role: "argument", Object: o.symbol(objectOf(p.info, a)), Type: o.named(p.info.TypeOf(a)), Call: &at, Slot: &slot}
					if v := p.info.Types[a].Value; v != nil {
						s := v.ExactString()
						if v.Kind() == constant.String {
							s = constant.StringVal(v)
						}
						r.Value = &s
					}
					if params != nil && i < params.Len() {
						r.Parameter = o.symbol(params.At(i))
					}
					rows = append(rows, r)
				}
			case *ast.CompositeLit:
				rows = append(rows, fact{Site: o.node(x), Role: "composite", Type: o.named(p.info.TypeOf(x))})
			}
			return true
		})
	}
	for _, name := range p.pkg.Scope().Names() {
		a, ok := p.pkg.Scope().Lookup(name).(*types.TypeName)
		if !ok || types.IsInterface(a.Type()) {
			continue
		}
		for _, name := range p.pkg.Scope().Names() {
			b, ok := p.pkg.Scope().Lookup(name).(*types.TypeName)
			if !ok {
				continue
			}
			iface, ok := b.Type().Underlying().(*types.Interface)
			if !ok || (!types.Implements(a.Type(), iface) && !types.Implements(types.NewPointer(a.Type()), iface)) {
				continue
			}
			x, y := o.symbol(a), o.symbol(b)
			if x.Declaration != nil {
				rows = append(rows, fact{Site: *x.Declaration, Role: "implements", Object: x, Type: y})
			}
		}
	}
	return rows
}

const repeatFlowSHA = "624b8ee412edc78b17f02b863d1b8d7a435f7eb36c442b61ce08a16008550051"

// TestP2CompilerFacts emits selected sealed mini-root facts only. It never
// loads the full Lane fixture from the Gortex corpus; its labels use saved P0 facts.
func TestP2CompilerFacts(t *testing.T) {
	root, out := os.Getenv("P2_FIXTURES"), os.Getenv("P2_GO_FACTS_DIR")
	if root == "" && out == "" {
		t.Skip("reviewed compiler receipt invocation only")
	}
	if root == "" || out == "" {
		t.Fatal("both fixture and receipt paths are required")
	}
	identity := map[string]string{}
	for _, name := range []string{"P2_REPOSITORY", "P2_RUN", "P2_ATTEMPT", "P2_JOB", "P2_H", "P2_TREE", "P2_EXECUTION", "P2_RECIPE_SHA"} {
		identity[name] = os.Getenv(name)
		if identity[name] == "" {
			t.Fatalf("missing run identity %s", name)
		}
	}
	for _, variant := range []string{"lane-mini", "gp", "gp-extra", "d131-valid", "d131-go-no-pending"} {
		t.Run(variant, func(t *testing.T) {
			if err := emit(t, filepath.Join(root, variant), filepath.Join(out, variant+".json"), identity); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func emit(t *testing.T, root, destination string, identity map[string]string) error {
	t.Helper()
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return err
	}
	fields := strings.Fields(string(mod))
	if len(fields) != 4 || fields[0] != "module" || fields[2] != "go" {
		return fmt.Errorf("expected dependency-free Go mini module")
	}
	o := oracle{
		fset:    token.NewFileSet(),
		module:  fields[1],
		version: "go" + fields[3],
		inputs:  map[string][]*ast.File{},
		files:   map[string]string{},
		loaded:  map[string]packageFiles{},
		loading: map[string]bool{},
	}
	// Use a separate file set so imported stdlib source paths cannot be
	// mistaken for a fixture declaration with a matching relative path.
	o.external = importer.ForCompiler(token.NewFileSet(), "source", nil)
	if err := fs.WalkDir(os.DirFS(root), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() || (p != "go.mod" && !strings.HasSuffix(p, ".go")) {
			return fmt.Errorf("unexpected mini input %q", p)
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		if err != nil {
			return err
		}
		o.files[p] = fmt.Sprintf("%x", sha256.Sum256(b))
		if filepath.Base(root) == "gp" && p == "flow.go" && o.files[p] != repeatFlowSHA {
			return fmt.Errorf("repeat-key source hash mismatch: %s", p)
		}
		if p == "go.mod" {
			return nil
		}
		f, err := parser.ParseFile(o.fset, p, b, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return err
		}
		for _, g := range f.Comments {
			for _, c := range g.List {
				if strings.HasPrefix(c.Text, "//go:build") || strings.HasPrefix(c.Text, "// +build") {
					return fmt.Errorf("unexpected build constraints in %q", p)
				}
			}
		}
		pkg := path.Join(o.module, path.Dir(p))
		o.inputs[pkg] = append(o.inputs[pkg], f)
		return nil
	}); err != nil {
		return err
	}
	if filepath.Base(root) == "gp" && o.files["flow.go"] != repeatFlowSHA {
		return fmt.Errorf("verified repeat-key source missing")
	}
	if len(o.inputs) == 0 {
		return fmt.Errorf("no source input")
	}
	pkgs := make([]string, 0, len(o.inputs))
	for p := range o.inputs {
		pkgs = append(pkgs, p)
	}
	sort.Strings(pkgs)
	var facts []fact
	for _, name := range pkgs {
		if _, err := o.Import(name); err != nil {
			return fmt.Errorf("check %s: %w", name, err)
		}
		facts = append(facts, o.facts(o.loaded[name])...)
	}
	var stdlib []string
	for _, group := range o.inputs {
		for _, f := range group {
			for _, spec := range f.Imports {
				name, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				if name != o.module && !strings.HasPrefix(name, o.module+"/") {
					stdlib = append(stdlib, name)
				}
			}
		}
	}
	sort.Strings(stdlib)
	stdlib = slices.Compact(stdlib)
	body, err := json.Marshal(struct {
		Schema      string            `json:"schema"`
		Identity    map[string]string `json:"identity"`
		Version     string            `json:"version"`
		OS          string            `json:"os"`
		Arch        string            `json:"arch"`
		Module      string            `json:"module"`
		GoVersion   string            `json:"go_version"`
		Loader      string            `json:"loader"`
		Diagnostics []string          `json:"diagnostics"`
		Imports     []string          `json:"stdlib_imports"`
		Files       map[string]string `json:"files"`
		Packages    []string          `json:"packages"`
		Facts       []fact            `json:"facts"`
	}{"p2-go-facts/v2", identity, runtime.Version(), runtime.GOOS, runtime.GOARCH, o.module, o.version,
		"go/importer:source", []string{}, stdlib, o.files, pkgs, facts})
	if err != nil {
		return err
	}
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(body, '\n'))
	return errors.Join(err, file.Close())
}
