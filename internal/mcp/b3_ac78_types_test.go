package mcp

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"runtime"
	"strings"
)

type ac78TypeBinding struct {
	Position          token.Position  `json:"position"`
	Callee            string          `json:"callee"`
	ObjectKind        string          `json:"object_kind"`
	DeclaringPosition *token.Position `json:"declaring_position"`
	Initializer       *string         `json:"initializer"`
}

type ac78Bindings struct {
	Calls  []ac78TypeBinding `json:"calls"`
	Errors []string          `json:"errors"`
}

func ac78TypeBindings(source string) ac78Bindings {
	out := ac78Bindings{Calls: []ac78TypeBinding{}, Errors: []string{}}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "z.go", source, parser.AllErrors)
	if err != nil {
		out.Errors = append(out.Errors, err.Error())
	}
	if file == nil {
		return out
	}
	info := types.Info{Uses: make(map[*ast.Ident]types.Object)}
	cfg := types.Config{
		// The only import in z.go is the standard library's os. Read it
		// from GOROOT rather than depending on installed export archives.
		Importer: importer.ForCompiler(fset, "source", nil),
		Error:    func(err error) { out.Errors = append(out.Errors, err.Error()) },
	}
	errorsBeforeCheck := len(out.Errors)
	if _, err := cfg.Check("p", fset, []*ast.File{file}, &info); err != nil && len(out.Errors) == errorsBeforeCheck {
		out.Errors = append(out.Errors, err.Error())
	}
	initializers := make(map[*types.Var]string)
	for _, init := range info.InitOrder {
		start := fset.Position(init.Rhs.Pos()).Offset
		end := fset.Position(init.Rhs.End()).Offset
		for _, v := range init.Lhs {
			initializers[v] = source[start:end]
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		binding := ac78TypeBinding{Position: fset.Position(call.Pos()), ObjectKind: "Unknown"}
		var name *ast.Ident
		switch fun := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			name = fun
		case *ast.SelectorExpr:
			name = fun.Sel
		}
		if name != nil {
			binding.Callee = name.Name
		}
		obj := info.Uses[name]
		switch obj := obj.(type) {
		case *types.Builtin:
			binding.ObjectKind = "Builtin"
		case *types.Var:
			binding.ObjectKind = "Var"
			if text, ok := initializers[obj]; ok {
				binding.Initializer = &text
			}
		case *types.Func:
			binding.ObjectKind = "Func"
		}
		if obj != nil && obj.Pos().IsValid() {
			p := fset.Position(obj.Pos())
			if rel, err := filepath.Rel(runtime.GOROOT(), p.Filename); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				p.Filename = "$GOROOT/" + filepath.ToSlash(rel)
			}
			binding.DeclaringPosition = &p
		}
		out.Calls = append(out.Calls, binding)
		return true
	})
	return out
}
