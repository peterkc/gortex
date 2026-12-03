package languages

import (
	"bytes"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"go/types"
	"unicode"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

// goBuiltinShadowAliases records local binding evidence by call byte offset.
// An empty value means the binding is known, but its target is not. Use the
// standard parser's lexical objects rather than reconstructing Go scopes from
// line ranges (which cannot distinguish the two sides of a := or sibling blocks).
// This does not type-check or load imports.
func goBuiltinShadowAliases(src []byte, calls []goDeferredCall) map[uint32]string {
	if !needsGoBuiltinShadowParse(src, calls) {
		return nil
	}
	return parseGoBuiltinShadowAliases(src)
}

// Only parse when a called builtin name also occurs outside a known call
// start. Do not infer calls from '(' alone: a binding can have a parenthesized
// type, as in func f(len (func())). Comments and strings may conservatively
// trigger the parse; they cannot provide binding evidence.
func needsGoBuiltinShadowParse(src []byte, calls []goDeferredCall) bool {
	names := map[string]struct{}{}
	callStarts := map[uint32]struct{}{}
	for _, call := range calls {
		if call.isSelector || !goPredeclaredFunction(call.callName) {
			continue
		}
		names[call.callName] = struct{}{}
		if call.callNode != nil && !call.genericInst {
			callStarts[call.callNode.StartByte()] = struct{}{}
		}
	}
	for name := range names {
		for from := 0; from < len(src); {
			i := bytes.Index(src[from:], []byte(name))
			if i < 0 {
				break
			}
			start := from + i
			from = start + len(name)
			if _, knownCall := callStarts[uint32(start)]; knownCall {
				continue
			}
			before, _ := utf8.DecodeLastRune(src[:start])
			after, _ := utf8.DecodeRune(src[from:])
			if !goIdentRune(before) && !goIdentRune(after) {
				return true
			}
		}
	}
	return false
}

func goIdentRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

//nolint:staticcheck // See goBuiltinShadowAliases. Obj and Scope are only syntactic binding evidence.
func parseGoBuiltinShadowAliases(src []byte) map[uint32]string {
	files := token.NewFileSet()
	f, err := goparser.ParseFile(files, "source.go", src, 0)
	if err != nil {
		return nil
	}
	file := files.File(f.Pos())
	writes := map[*ast.Object]int{}
	initializers := map[*ast.AssignStmt]bool{}
	shadowed := map[uint32]*ast.Ident{}
	write := func(expr ast.Expr) {
		if id, ok := ast.Unparen(expr).(*ast.Ident); ok && id.Obj != nil {
			writes[id.Obj]++
		}
	}
	ast.PreorderStack(f, nil, func(n ast.Node, ancestors []ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				write(lhs)
			}
			if _, ok := ancestors[len(ancestors)-1].(*ast.BlockStmt); ok && n.Tok == token.DEFINE {
				initializers[n] = true
			}
		case *ast.RangeStmt:
			if n.Tok == token.ASSIGN {
				write(n.Key)
				write(n.Value)
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				write(n.X) // An escaped address defeats the non-reassignment proof.
			}
		case *ast.CallExpr:
			if id, ok := ast.Unparen(n.Fun).(*ast.Ident); ok && goPredeclaredFunction(id.Name) && id.Obj != nil && f.Scope.Lookup(id.Name) != id.Obj {
				shadowed[uint32(file.Offset(n.Pos()))] = id
			}
		}
		return true
	})
	aliases := make(map[uint32]string, len(shadowed))
	for offset, id := range shadowed {
		aliases[offset] = ""
		decl, ok := id.Obj.Decl.(*ast.AssignStmt)
		if !ok || !initializers[decl] || decl.End() > id.Pos() || len(decl.Lhs) != 1 || len(decl.Rhs) != 1 || writes[id.Obj] != 1 {
			continue
		}
		if rhs, ok := decl.Rhs[0].(*ast.Ident); ok && rhs.Obj == f.Scope.Lookup(rhs.Name) && types.Universe.Lookup(rhs.Name) == nil {
			aliases[offset] = rhs.Name
		}
	}
	return aliases
}

func goPredeclaredFunction(name string) bool {
	_, ok := types.Universe.Lookup(name).(*types.Builtin)
	return ok
}

func stampGoBuiltinShadow(edge *graph.Edge, alias string) {
	if alias == "" {
		// A qualified local stub cannot be rewritten by either builtin lookup
		// (including the identity-only store path) or bare-name resolution.
		edge.To = "unresolved::go-local::" + graph.UnresolvedName(edge.To)
		return
	}
	edge.To = "unresolved::" + alias
	edge.Meta = map[string]any{graph.MetaGoBuiltinAlias: alias}
}
