package languages

import (
	"go/ast"
	goparser "go/parser"
	"go/scanner"
	"go/token"

	"github.com/zzet/gortex/internal/graph"
)

// goLocalCallSites records bare calls to local bindings by byte offset.
// The standard parser distinguishes sibling blocks and the two sides of :=
// without type-checking or loading imports.
func goLocalCallSites(src []byte, calls []goDeferredCall) map[uint32]bool {
	if !needsGoLocalCallParse(src, calls) {
		return nil
	}
	return parseGoLocalCallSites(src)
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

//nolint:staticcheck // Obj and Scope are only syntactic binding evidence.
func parseGoLocalCallSites(src []byte) map[uint32]bool {
	files := token.NewFileSet()
	f, err := goparser.ParseFile(files, "source.go", src, 0)
	if err != nil {
		return nil
	}
	file := files.File(f.Pos())
	local := make(map[uint32]bool)
	for n := range ast.Preorder(f) {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			continue
		}
		if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && id.Obj != nil && f.Scope.Lookup(id.Name) != id.Obj {
			local[uint32(file.Offset(call.Pos()))] = true
		}
	}
	return local
}

// goDeferredArg pairs an argument edge emitted during the body walk with
// the call expression used by the file-wide lexical pass. Lines alone collide.
type goDeferredArg struct {
	start uint32
	edge  *graph.Edge
}

func stampGoLocalCall(edge *graph.Edge) {
	edge.Meta[graph.MetaGoLocalCallAlias] = true
	// A qualified local stub cannot be rewritten by builtin or bare-name lookup.
	edge.To = "unresolved::go-local::" + graph.UnresolvedName(edge.To)
}
