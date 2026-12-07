package languages

import (
	"go/ast"
	goparser "go/parser"
	"go/scanner"
	"go/token"
	"go/types"

	"github.com/zzet/gortex/internal/graph"
)

// goLocalCallAliases records local binding evidence by call byte offset.
// An empty value means the binding is known, but its target is not. Use the
// standard parser's lexical objects rather than reconstructing Go scopes from
// line ranges (which cannot distinguish the two sides of a := or sibling blocks).
// This does not type-check or load imports.
func goLocalCallAliases(src []byte, calls []goDeferredCall) map[uint32]string {
	if !needsGoLocalCallParse(src, calls) {
		return nil
	}
	return parseGoLocalCallAliases(src)
}

// Only parse when a bare call name also occurs outside a known call
// start. Do not infer calls from '(' alone: a binding can have a parenthesized
// type, as in func f(len (func())).
func needsGoLocalCallParse(src []byte, calls []goDeferredCall) bool {
	names := map[string]struct{}{}
	callStarts := map[uint32]struct{}{}
	for _, call := range calls {
		if call.isSelector || call.callName == "" {
			continue
		}
		names[call.callName] = struct{}{}
		if call.callNode != nil && !call.genericInst {
			callStarts[call.callNode.StartByte()] = struct{}{}
		}
	}
	if len(names) == 0 {
		return false
	}
	// Scan once, not once per distinct callee. Only an identifier token
	// outside the known calls can be its declaration.
	file := token.NewFileSet().AddFile("source.go", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, func(token.Position, string) {}, 0)
	var prev token.Token
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return false
		}
		// A function declaration name and a selector field cannot bind a local.
		if tok == token.IDENT && prev != token.FUNC && prev != token.PERIOD {
			_, called := names[lit]
			_, callSite := callStarts[uint32(file.Offset(pos))]
			if called && !callSite {
				return true
			}
		}
		prev = tok
	}
}

//nolint:staticcheck // See goLocalCallAliases. Obj and Scope are only syntactic binding evidence.
func parseGoLocalCallAliases(src []byte) map[uint32]string {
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
			if id, ok := ast.Unparen(n.Fun).(*ast.Ident); ok && id.Obj != nil && f.Scope.Lookup(id.Name) != id.Obj {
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

// goDeferredArg pairs an argument edge emitted during the body walk with
// the call expression used by the file-wide lexical pass. Lines alone collide.
type goDeferredArg struct {
	start uint32
	edge  *graph.Edge
}

func stampGoLocalCall(edge *graph.Edge, alias string) {
	edge.Meta[graph.MetaGoLocalCallAlias] = alias
	if alias == "" {
		// A qualified local stub cannot be rewritten by either builtin lookup
		// (including the identity-only store path) or bare-name resolution.
		edge.To = "unresolved::go-local::" + graph.UnresolvedName(edge.To)
		return
	}
	edge.To = "unresolved::" + alias
}
